import { useState } from "react";
import { Link } from "react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import { useCan } from "../api/auth";
import { Button } from "../ui/Button";
import { Card, CardHeader, CardFooter } from "../ui/Card";
import { Field, Input, Select, Switch, Textarea } from "../ui/Field";
import { StatusPill, Tag } from "../ui/Badge";
import { Skeleton } from "../ui/Skeleton";
import { Modal, useConfirm } from "../ui/Modal";
import { useToast, errorText } from "../ui/Toast";
import { formatBytes, formatDateTime, shortKey, timeAgo } from "../ui/format";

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
  /** The project's named volumes; absent for backups taken before v0.64. */
  volumes?: BackupVolume[];
  /** What the restore check of the database dump found; absent when none was asked for. */
  verify?: "verified" | "unverified" | "not_run" | "nothing";
  verify_detail?: string;
  /** The age public keys the archive was encrypted to; absent when it is plain. */
  encrypted_to?: string[];
  /** The Postgres server's other databases, which the dump does not hold. */
  databases_left_out?: string[];
  created_at: string;
}

interface BackupVolume {
  /** The compose file's key; empty when the compose file could not be read. */
  key: string;
  name?: string;
  status: "included" | "skipped" | "failed";
  reason?: string;
  note?: string;
  size?: number;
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
  skip_volumes: string[];
  verify: "off" | "weekly" | "every";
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
    mutationFn: (verify: boolean) =>
      api(`/projects/${project}/backups`, { method: "POST", body: JSON.stringify({ verify }) }),
    onSuccess: () => qc.invalidateQueries({ queryKey: key }),
  });
  const restore = useMutation({
    mutationFn: ({ id, volumes, identity }: { id: number; volumes: string[]; identity: string }) =>
      api(`/projects/${project}/backups/${id}/restore`, {
        method: "POST",
        body: JSON.stringify({ volumes, identity }),
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["projects", project] }),
  });
  // The backup whose restore dialog is open, when it holds volumes.
  const [restoring, setRestoring] = useState<Backup | null>(null);

  // The secret key is sent once and not kept: the mutation is reset when it
  // settles, so its variables no longer hold it.
  const runRestore = (b: Backup, volumes: string[], identity = "") =>
    restore.mutate(
      { id: b.id, volumes, identity },
      {
        onSettled: () => restore.reset(),
        onSuccess: () => {
          setRestoring(null);
          toast.ok(
            `Restored backup #${b.id}`,
            volumes.length
              ? "Deploy the project to apply the restored files and start the services again."
              : "Deploy the project to apply the restored files.",
          );
        },
        onError: (e) => toast.err("Restore failed", errorText(e)),
      },
    );

  const doRestore = async (b: Backup) => {
    if (restorable(b).length > 0 || b.encrypted_to?.length) {
      setRestoring(b);
      return;
    }
    const ok = await confirm({
      title: `Restore backup #${b.id}?`,
      body: restoreText(b),
      confirmLabel: "Restore files",
    });
    if (ok) runRestore(b, []);
  };

  const backUp = (verify: boolean) =>
    create.mutate(verify, {
      onSuccess: (b) => {
        const rec = b as Backup;
        if (rec.verify === "unverified") toast.err("Backup saved, but its database dump did not pass the restore check", rec.verify_detail);
        else if (rec.verify === "not_run") toast.err("Backup saved, but the restore check could not run", rec.verify_detail);
        else toast.ok("Backup complete", rec.verify === "verified" ? `Restore check: ${rec.verify_detail}` : undefined);
      },
      onError: (e) => toast.err("Backup failed", errorText(e)),
    });

  return (
    <div className="max-w-5xl space-y-5">
      <Card className="overflow-hidden">
        <CardHeader
          title="Backups"
          description="Each backup archives the project directory (Compose files, .env, configs), its named volumes, and a database dump for template databases."
          actions={
            can("member") && (
              <div className="flex gap-2">
                <Button
                  size="sm"
                  loading={create.isPending && create.variables}
                  disabled={create.isPending}
                  title="Also load the database dump into a throwaway database and count its tables and rows"
                  onClick={() => backUp(true)}
                >
                  Back up and verify
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  icon="archive"
                  loading={create.isPending && !create.variables}
                  disabled={create.isPending}
                  onClick={() => backUp(false)}
                >
                  Back up now
                </Button>
              </div>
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
                      {b.databases_left_out?.length ? (
                        <div className="mt-1 max-w-72 break-words text-xs text-fg3">
                          <span className="text-warn">Databases not backed up: </span>
                          <code className="font-mono text-fg2">{b.databases_left_out.join(", ")}</code>. Windlass dumps one
                          Postgres database per project.
                        </div>
                      ) : null}
                      {b.volumes?.map((v) => <VolumeLine key={v.key} v={v} />)}
                      {b.status === "done" && b.verify && <VerifyLine b={b} />}
                    </td>
                    <td className="whitespace-nowrap px-4 py-3 text-fg2">
                      {b.destination === "s3" ? "S3" : "This server"}
                      {b.encrypted_to?.length ? (
                        <Tag className="ml-2" tone="accent">
                          <span title={`Encrypted to ${b.encrypted_to.join(" and ")}`}>Encrypted</span>
                        </Tag>
                      ) : null}
                    </td>
                    <td className="whitespace-nowrap px-4 py-3 text-right tabular-nums text-fg2">{formatBytes(b.size)}</td>
                    <td className="px-4 py-3">
                      {b.status === "done" && b.db_dump === "failed" ? (
                        <>
                          <StatusPill tone="warn">No database dump</StatusPill>
                          {b.db_dump_error && (
                            <div className="mt-1 max-w-56 text-xs text-fg3">{b.db_dump_error}</div>
                          )}
                        </>
                      ) : b.status === "done" && b.verify === "unverified" ? (
                        <StatusPill tone="err">Dump did not restore</StatusPill>
                      ) : b.status === "done" && b.volumes?.some((v) => v.status === "failed") ? (
                        <StatusPill tone="warn">Volume not copied whole</StatusPill>
                      ) : b.status === "done" && b.databases_left_out?.length ? (
                        <StatusPill tone="warn">Some databases left out</StatusPill>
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

      <ScheduleEditor project={project} latest={backups.data?.find((b) => b.volumes?.length)} />
      {restoring && (
        <RestoreDialog
          backup={restoring}
          pending={restore.isPending}
          onClose={() => setRestoring(null)}
          onRestore={(volumes, identity) => runRestore(restoring, volumes, identity)}
        />
      )}
    </div>
  );
}

// restorable lists the volumes a restore can put back from b.
function restorable(b: Backup): BackupVolume[] {
  return (b.volumes ?? []).filter((v) => v.status === "included" && v.key);
}

// restoreText says what restoring b does to the project's files.
function restoreText(b: Backup): string {
  return (
    `The project directory is replaced with the copy taken ${timeAgo(b.created_at)}. Running containers are not touched until you deploy.` +
    (b.skipped_paths?.length
      ? ` ${b.skipped_paths.map((s) => s.path).join(", ")} ${b.skipped_paths.length === 1 ? "is" : "are"} not in this backup and stay as they are now.`
      : "") +
    (b.db_dump === "failed" || !b.db_dump
      ? " This backup has no database dump. If the project keeps a database directory, it is replaced with the copy in the backup while the database runs, so stop the database first."
      : "")
  );
}

const verifyLabel: Record<NonNullable<Backup["verify"]>, string> = {
  verified: "Restore check passed",
  unverified: "Restore check failed",
  not_run: "Restore check could not run",
  nothing: "No restore check",
};

// VerifyLine says what loading the backup's dump into a throwaway database found.
function VerifyLine({ b }: { b: Backup }) {
  const v = b.verify!;
  const tone = v === "unverified" ? "text-err" : v === "not_run" ? "text-warn" : v === "verified" ? "text-ok" : "";
  return (
    <div className="mt-1 max-w-72 break-words text-xs text-fg3">
      <span className={tone}>{verifyLabel[v]}</span>
      {b.verify_detail ? `: ${b.verify_detail}` : ""}
    </div>
  );
}

function VolumeLine({ v }: { v: BackupVolume }) {
  const name = v.key ? <code className="font-mono text-fg2">{v.key}</code> : "Volumes";
  if (v.status === "included") {
    return (
      <div className="mt-1 max-w-72 text-xs text-fg3">
        Volume {name} ({formatBytes(v.size ?? 0)}){v.note ? `: ${v.note}` : ""}
      </div>
    );
  }
  return (
    <div className="mt-1 max-w-72 text-xs text-fg3">
      {v.status === "failed" ? <span className="text-warn">Not copied whole: </span> : "Left out "}
      {v.key ? "volume " : ""}
      {name}
      {v.reason ? `: ${v.reason}` : ""}
    </div>
  );
}

// RestoreDialog confirms a restore of a backup that holds volumes or is
// encrypted. It asks which volumes to put back, and for the secret key of an
// encrypted backup. No volume is chosen at first: putting one back replaces
// live data, and needs the services that use it stopped. The key lives in
// this dialog's state only, so closing it drops the key.
function RestoreDialog({
  backup,
  pending,
  onClose,
  onRestore,
}: {
  backup: Backup;
  pending: boolean;
  onClose: () => void;
  onRestore: (volumes: string[], identity: string) => void;
}) {
  const [chosen, setChosen] = useState<string[]>([]);
  const [identity, setIdentity] = useState("");
  const vols = restorable(backup);
  const encrypted = (backup.encrypted_to?.length ?? 0) > 0;
  return (
    <Modal
      onClose={onClose}
      title={`Restore backup #${backup.id}?`}
      description={restoreText(backup)}
      width={480}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            data-autofocus={!encrypted || undefined}
            variant="dangerSolid"
            loading={pending}
            disabled={encrypted && identity.trim() === ""}
            onClick={() => onRestore(chosen, identity)}
          >
            {chosen.length === 0
              ? "Restore files"
              : `Restore files and ${chosen.length} ${chosen.length === 1 ? "volume" : "volumes"}`}
          </Button>
        </>
      }
    >
      {encrypted && (
        <Field
          className="mb-4"
          label="Secret key"
          hint={`This backup is encrypted to ${backup.encrypted_to!.map(shortKey).join(" and ")}. Paste the matching AGE-SECRET-KEY-1... line. It is used for this restore and not stored.`}
        >
          <Textarea
            data-autofocus
            rows={2}
            spellCheck={false}
            autoComplete="off"
            className="font-mono text-xs"
            value={identity}
            onChange={(e) => setIdentity(e.target.value)}
            placeholder="AGE-SECRET-KEY-1..."
          />
        </Field>
      )}
      {vols.length > 0 && (
        <p className="text-sm text-fg2">
          Volumes are left as they are unless you choose them. A chosen volume&apos;s contents are replaced with the
          copy in this backup, so stop every service that uses it first; the restore refuses while one runs.
        </p>
      )}
      <div className="mt-3 space-y-3 empty:hidden">
        {vols.map((v) => (
          <Switch
            key={v.key}
            checked={chosen.includes(v.key)}
            onChange={(on) => setChosen(on ? [...chosen, v.key] : chosen.filter((k) => k !== v.key))}
            label={`Put back volume ${v.key}`}
            description={`${formatBytes(v.size ?? 0)}${v.note ? `; ${v.note}` : ""}`}
          />
        ))}
      </div>
    </Modal>
  );
}

function ScheduleEditor({ project, latest }: { project: string; latest?: Backup }) {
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
  // The volumes the newest backup found, and any left out already, so a
  // volume stays listed while it is left out.
  const volumeKeys = [
    ...new Set([
      ...(latest?.volumes ?? [])
        .filter((v) => v.key && !(v.status === "skipped" && !current.skip_volumes.includes(v.key)))
        .map((v) => v.key),
      ...current.skip_volumes,
    ]),
  ].sort();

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
          <Field label="Check the dump restores" className="w-52">
            <Select
              value={current.verify}
              disabled={!editable || !current.enabled}
              onChange={(e) => update({ verify: e.target.value as Schedule["verify"] })}
            >
              <option value="off">Never</option>
              <option value="weekly">Once a week</option>
              <option value="every">Every backup</option>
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
        {current.verify !== "off" && current.enabled && (
          <p className="text-sm text-fg3">
            The check loads the database dump into a throwaway copy of the database, with no network, and counts the
            tables and rows. It needs free memory for that copy, set in Settings, Backups.
          </p>
        )}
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
        {volumeKeys.length > 0 && (
          <div className="space-y-3 border-t border-hairline pt-4">
            <p className="text-sm text-fg3">
              Volumes every backup copies, manual ones included. Turn one off to leave it out, such as a cache.
            </p>
            {volumeKeys.map((k) => (
              <Switch
                key={k}
                checked={!current.skip_volumes.includes(k)}
                onChange={(on) =>
                  update({
                    skip_volumes: on ? current.skip_volumes.filter((s) => s !== k) : [...current.skip_volumes, k],
                  })
                }
                disabled={!editable}
                label={`Back up volume ${k}`}
              />
            ))}
          </div>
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
