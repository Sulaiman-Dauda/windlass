import { useState } from "react";
import { Link } from "react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import { useCan } from "../api/auth";
import { Button } from "../ui/Button";
import { Card, CardHeader, CardFooter } from "../ui/Card";
import { Field, Input, Select, Switch } from "../ui/Field";
import { StatusPill } from "../ui/Badge";
import { Skeleton } from "../ui/Skeleton";
import { useConfirm } from "../ui/Modal";
import { useToast, errorText } from "../ui/Toast";
import { formatBytes, formatDateTime, timeAgo } from "../ui/format";

interface Backup {
  id: number;
  kind: string;
  destination: string;
  size: number;
  status: string;
  error?: string;
  /** Absent for backups taken before v0.62, which did not record it. */
  db_dump?: "included" | "failed" | "none";
  db_dump_error?: string;
  /** Paths the archive left out; a restore keeps them as they are. */
  skipped_paths?: { path: string; kind: "requested" | "unreadable"; reason: string }[];
  created_at: string;
}

// What the archive holds besides the project files.
const dumpNote: Record<NonNullable<Backup["db_dump"]>, string> = {
  included: "Files and database dump",
  failed: "Files only",
  none: "Files; no database container found",
};

// Backups taken before Windlass recorded the dump have no db_dump.
const unrecordedDump = "Database dump not recorded";

interface Schedule {
  interval: string;
  destination: string;
  retention_count: number;
  enabled: boolean;
}

export default function BackupsTab({ project }: { project: string }) {
  const qc = useQueryClient();
  const can = useCan();
  const confirm = useConfirm();
  const toast = useToast();
  const key = ["projects", project, "backups"];
  const backups = useQuery<Backup[]>({
    queryKey: key,
    queryFn: () => api(`/projects/${project}/backups`),
  });

  const create = useMutation({
    mutationFn: () => api(`/projects/${project}/backups`, { method: "POST" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: key }),
  });
  const restore = useMutation({
    mutationFn: (id: number) => api(`/projects/${project}/backups/${id}/restore`, { method: "POST" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["projects", project] }),
  });

  const doRestore = async (b: Backup) => {
    const ok = await confirm({
      title: `Restore backup #${b.id}?`,
      body:
        `The project directory is replaced with the copy taken ${timeAgo(b.created_at)}. Running containers are not touched until you deploy.` +
        (b.skipped_paths?.length
          ? ` ${b.skipped_paths.map((s) => s.path).join(", ")} ${b.skipped_paths.length === 1 ? "is" : "are"} not in this backup and stay as they are now.`
          : "") +
        (b.db_dump === "failed" || !b.db_dump
          ? " This backup has no database dump. If the project keeps a database directory, it is replaced with the copy in the backup while the database runs, so stop the database first."
          : ""),
      confirmLabel: "Restore files",
    });
    if (!ok) return;
    restore.mutate(b.id, {
      onSuccess: () => toast.ok(`Restored backup #${b.id}`, "Deploy the project to apply the restored files."),
      onError: (e) => toast.err("Restore failed", errorText(e)),
    });
  };

  return (
    <div className="max-w-5xl space-y-5">
      <Card className="overflow-hidden">
        <CardHeader
          title="Backups"
          description="Each backup archives the project directory (Compose files, .env, configs) plus a database dump for template databases."
          actions={
            can("member") && (
              <Button
                variant="primary"
                size="sm"
                icon="archive"
                loading={create.isPending}
                onClick={() =>
                  create.mutate(undefined, {
                    onSuccess: () => toast.ok("Backup complete"),
                    onError: (e) => toast.err("Backup failed", errorText(e)),
                  })
                }
              >
                Back up now
              </Button>
            )
          }
        />
        {backups.isLoading ? (
          <div className="p-5">
            <Skeleton className="h-5 w-1/2" />
          </div>
        ) : backups.data && backups.data.length > 0 ? (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[640px] text-sm">
              <thead>
                <tr className="border-b border-hairline bg-surface2 text-left text-xs text-fg3">
                  <th className="h-9 px-5 font-medium">Backup</th>
                  <th className="h-9 px-4 font-medium">Contents</th>
                  <th className="h-9 px-4 font-medium">Stored in</th>
                  <th className="h-9 px-4 text-right font-medium">Size</th>
                  <th className="h-9 px-4 font-medium">Status</th>
                  <th className="h-9 w-24" aria-hidden="true" />
                </tr>
              </thead>
              <tbody className="divide-y divide-hairline">
                {backups.data.map((b) => (
                  <tr key={b.id} className="transition-colors hover:bg-surface2">
                    <td className="px-5 py-3">
                      <div className="whitespace-nowrap font-semibold text-fg">{formatDateTime(b.created_at)}</div>
                      <div className="text-xs text-fg3">
                        #{b.id} · {timeAgo(b.created_at)}
                      </div>
                    </td>
                    <td className="px-4 py-3 text-fg2">
                      <div>{b.kind}</div>
                      {b.status === "done" && (
                        <div className="whitespace-nowrap text-xs text-fg3">
                          {b.db_dump ? dumpNote[b.db_dump] : unrecordedDump}
                        </div>
                      )}
                      {b.status === "done" &&
                        b.skipped_paths?.map((s) => (
                          <div key={s.path} className="mt-1 max-w-72 text-xs text-fg3">
                            Left out <code className="font-mono text-fg2">{s.path}</code>: {s.reason}
                          </div>
                        ))}
                    </td>
                    <td className="whitespace-nowrap px-4 py-3 text-fg2">{b.destination === "s3" ? "S3" : "This server"}</td>
                    <td className="whitespace-nowrap px-4 py-3 text-right tabular-nums text-fg2">{formatBytes(b.size)}</td>
                    <td className="px-4 py-3">
                      {b.status === "done" && b.db_dump === "failed" ? (
                        <>
                          <StatusPill tone="warn">No database dump</StatusPill>
                          {b.db_dump_error && (
                            <div className="mt-1 max-w-56 text-xs text-fg3">{b.db_dump_error}</div>
                          )}
                        </>
                      ) : b.status === "done" && b.skipped_paths?.some((s) => s.kind === "unreadable") ? (
                        <StatusPill tone="warn">Some files left out</StatusPill>
                      ) : b.status === "done" ? (
                        <StatusPill tone="ok">Complete</StatusPill>
                      ) : b.status === "failed" ? (
                        <>
                          <StatusPill tone="err">Failed</StatusPill>
                          {b.error && <div className="mt-1 max-w-56 break-words text-xs text-fg3">{b.error}</div>}
                        </>
                      ) : (
                        <StatusPill tone="accent" busy>
                          {b.status}
                        </StatusPill>
                      )}
                    </td>
                    <td className="px-4 py-3 text-right">
                      {b.status === "done" && can("member") && (
                        <Button size="xs" icon="rollback" onClick={() => doRestore(b)} disabled={restore.isPending}>
                          Restore
                        </Button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p className="px-5 py-8 text-center text-sm text-fg3">No backups yet.</p>
        )}
      </Card>

      <ScheduleEditor project={project} />
    </div>
  );
}

function ScheduleEditor({ project }: { project: string }) {
  const qc = useQueryClient();
  const can = useCan();
  const toast = useToast();
  const key = ["projects", project, "backup-schedule"];
  const schedule = useQuery<Schedule>({
    queryKey: key,
    queryFn: () => api(`/projects/${project}/backups/schedule`),
  });
  const [draft, setDraft] = useState<Schedule | null>(null);
  const current = draft ?? schedule.data ?? null;
  const editable = can("member");

  const save = useMutation({
    mutationFn: (s: Schedule) =>
      api(`/projects/${project}/backups/schedule`, {
        method: "PUT",
        body: JSON.stringify(s),
      }),
    onSuccess: () => {
      setDraft(null);
      toast.ok("Schedule saved");
      qc.invalidateQueries({ queryKey: key });
    },
    onError: (e) => toast.err("Could not save the schedule", errorText(e)),
  });

  if (!current) return null;

  const update = (patch: Partial<Schedule>) => setDraft({ ...current, ...patch });

  return (
    <Card>
      <CardHeader title="Schedule" description="Automatic backups, with older ones pruned past the retention count." />
      <div className="space-y-4 px-5 py-4">
        <Switch
          checked={current.enabled}
          onChange={(enabled) => update({ enabled })}
          disabled={!editable}
          label="Back up on a schedule"
        />
        <div className="flex flex-wrap items-end gap-3">
          <Field label="Every" className="w-40">
            <Select
              value={current.interval}
              disabled={!editable || !current.enabled}
              onChange={(e) => update({ interval: e.target.value })}
            >
              <option value="hourly">Hour</option>
              <option value="daily">Day</option>
              <option value="weekly">Week</option>
            </Select>
          </Field>
          <Field label="Store in" className="w-44">
            <Select
              value={current.destination}
              disabled={!editable || !current.enabled}
              onChange={(e) => update({ destination: e.target.value })}
            >
              <option value="local">This server</option>
              <option value="s3">S3</option>
            </Select>
          </Field>
          <Field label="Keep the last" className="w-32">
            <Input
              type="number"
              min={1}
              disabled={!editable || !current.enabled}
              value={current.retention_count}
              onChange={(e) => update({ retention_count: parseInt(e.target.value, 10) || 7 })}
            />
          </Field>
        </div>
        {current.destination === "s3" && (
          <p className="text-sm text-fg3">
            Backups go to the S3 bucket an admin sets in{" "}
            {can("admin") ? (
              <Link to="/settings/backups" className="text-accent hover:underline">
                Settings, Backups
              </Link>
            ) : (
              "Settings, Backups"
            )}
            . Until it is set, these backups fail.
          </p>
        )}
      </div>
      {editable && (
        <CardFooter note={draft ? "Unsaved changes." : undefined}>
          {draft && (
            <Button size="sm" variant="ghost" onClick={() => setDraft(null)}>
              Discard
            </Button>
          )}
          <Button size="sm" variant="primary" onClick={() => save.mutate(current)} disabled={draft === null} loading={save.isPending}>
            Save schedule
          </Button>
        </CardFooter>
      )}
    </Card>
  );
}
