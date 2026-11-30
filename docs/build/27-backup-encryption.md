# 27 Backup encryption

Status: built 30/11/2026 on `feat/backup-encryption`, stacked on `feat/verified-restore`.
U4 of the v0.64 plan (#88).

## Goal

An admin can have new backups encrypted with age to one or two public keys. Windlass holds
only public keys. A key is used only once its owner has opened a code encrypted to it. A
restore of an encrypted backup takes the secret key in the request, checks it against the
backup's keys first, and decrypts and authenticates the whole archive before the project
is touched. A change of keys between finished backups alerts once as
`backup_key_changed` and shows under Needs you for 7 days.

## Touches

- `go.mod`, `go.sum`: `filippo.io/age` v1.3.2.
- `migrations/0018_backup_encryption.sql`: `backups.encrypted_to`. Plain ADD COLUMN.
- `internal/store/queries/backups.sql`: `FinishBackup` writes `encrypted_to`.
- `internal/agent/agent.go`, `local/archive.go`, `local/encrypt.go`, `fake/fake.go`:
  `ArchiveReq.Recipients`, `DecryptArchive`, `ErrWrongKey`, `ErrNotAKey`. The archive is
  tar, gzip, then age, named `.tar.gz.age`; the SHA-256 is of the ciphertext. Decrypted
  copies are `.windlass-decrypt-` files in the backups dir; one a crash leaves is removed at
  the next start.
- `internal/backups/encrypt.go`, `service.go`: the `backups_encryption_recipients`
  setting, the key check (`StartKeyCheck`, `FinishKeyCheck`, `DisableEncryption`), keys
  read at each backup, `Restore(..., identity)`, and `noteKeys`, which compares each finished
  backup's keys with the `backups_encryption_last_used` setting and publishes
  `backup.key_changed` on a change.
- `internal/attention`, `internal/notify`, `internal/alerts`: `backup_key_changed`, sent by
  alerts from the event, not from its sweep.
- `internal/api/backups.go`, `api.go`: `encrypted_to` on backups, `identity` on restore,
  `/system/backups/encryption` (GET admin; POST check, PUT, DELETE admin and browser only),
  audit `backup.encryption` with public keys only.
- `web/src`: Settings, Backups, Encryption; Backups tab tag and the restore dialog's key
  field; alert label and icon.
- `api/openapi.yaml`, `docs/backups-and-restore.md`, `docs/life-without-the-panel.md`, `docs/security.md`,
  `docs/alerts.md`.

## Decisions

- `filippo.io/age` v1.3.2, with `filippo.io/hpke` under it: Pablo chose age keys on 29/11.
  It is the reference Go implementation from age's author, so an archive opens by hand with
  the `age` CLI. It adds 333,540 bytes (0.8%) to the binary.
- `github.com/containerd/errdefs` is not new: `internal/agent/local/volumes.go` has
  imported it since unit 24, and `go mod tidy` moved it out of the indirect block.

## Risk and rollback

Off by default. A setting that cannot be read, or a stored key age cannot parse, fails the
backup rather than writing a plain archive. The dump spool stays plain on disk while a
backup runs, as before; the decrypted copy is plain on disk while a restore runs. Migration
0018 is forward only; an older binary ignores the column and cannot restore an encrypted
archive, which `age -d` still opens by hand. Rollback is the previous binary.

## Done when

`make test` passes with `TestEncryptedArchiveRoundTrip`, `TestEncryptedArchiveOpensByHand`,
`TestDecryptRefusesATamperedArchive`, `TestDecryptRefusesTheWrongKey`,
`TestArchiveRefusesABadRecipient`, `TestKeyCheck`, `TestEncryptedBackupAndRestore`,
`TestEncryptionSettingUnreadableFailsTheBackup`, `TestBackupKeyChanged`,
`TestKeyChangeNoticedOnce`, `TestBackupKeyChangedSentFromItsEvent`,
`TestDecryptBlamesAFullDiskNotTheArchive` and `TestBackupEncryptionAPI`; `make test-integration` passes
`TestEncryptedS3BackupRestoresOnTheRealAgent`; an archive opens with the real `age` CLI; a
fresh-context review and a Codex pass have read the diff.

A Fable 5.2 review of v0.64 found two more, fixed on this branch. The key change row compared
a project's two newest backups, so retention of 1 pruned the backup before the change and two
backups between alert sweeps hid it; the change is now noticed as each backup finishes,
against a stored record. A disk that filled while a restore decrypted was reported as a
changed archive; it now says to check the backups directory's free disk.

A fresh-context review of that fix found five more, fixed with tests. A backup that started
before the keys changed and finished after a newer one was recorded as a second change, so it
is now recorded only when its keys are the ones set. The same keys in another order were a
change. A record that could not be read was written over, and also failed the whole Needs you
list and every alert. The alert went only to channels set to the backup's project, though the
keys are one setting for all projects. A deploy's steps could fill the alerts buffer and drop
the change event, which is never sent again, so backup events now have their own buffer.
