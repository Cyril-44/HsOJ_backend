# Judge artifact bucket backups

Worker-issued UUID objects live in the separate `hsoj-judge-artifacts` bucket. The existing `hsoj-minio-backup.service` continues backing up the configured main bucket to the existing `minio/` Alist namespace and keeps its current manifest. Artifact backups use the same streaming pack format with an independent SQLite manifest, flock, and the `minio/hsoj-judge-artifacts/` namespace on each configured Alist target.

## Prerequisites

- Create `/etc/hsoj/artifact-backup.env` as a root-only copy of `/etc/hsoj/backup.env`. It keeps the existing Alist and MinIO endpoint settings, but replaces only `MINIO_ACCESS_KEY` and `MINIO_SECRET_KEY` with the dedicated read-only artifact-bucket key. Set `MINIO_BUCKET=hsoj-files` in this file as a guard; the service explicitly selects `hsoj-judge-artifacts` with `--bucket` and uses a separate manifest and namespace. `MINIO_CONFIG_YAML` may continue pointing at the API config because the env-file credentials take precedence.
- Create the env file privately without putting secrets in shell history or process arguments:

  ```sh
  sudo install -m 0600 /etc/hsoj/backup.env /etc/hsoj/artifact-backup.env
  sudoedit /etc/hsoj/artifact-backup.env
  ```

  In the editor, replace the two MinIO credential values with the artifact read-only key and set `MINIO_BUCKET=hsoj-files`. Keep the file owned by root with mode `0600`.
- The dedicated MinIO key needs list access on `hsoj-judge-artifacts` and object read access within that bucket. The backup service does not write to MinIO.
- Create the `hsoj-judge-artifacts` bucket before enabling the timer. The backup command does not create or mutate source buckets.
- The service user must be able to write `/var/lib/hsoj-backup` and acquire its lock under `/run/lock`, as for the existing backup service.
- Install the updated backup scripts and the two `hsoj-minio-artifact-backup.*` unit files from this directory on the host. This change does not install or enable them automatically.

## Enable the optional daily backup

Copy the unit files to `/etc/systemd/system/`, then run:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now hsoj-minio-artifact-backup.timer
sudo systemctl start hsoj-minio-artifact-backup.service
sudo journalctl -u hsoj-minio-artifact-backup.service
```

The service reads `/etc/hsoj/artifact-backup.env`, writes `/var/lib/hsoj-backup/minio-judge-artifacts-manifest.db`, locks `/run/lock/hsoj-minio-judge-artifacts-backup.lock`, and publishes its independent index at `<ALIST_BASE_PATH>/minio/hsoj-judge-artifacts/index.json`. To run it manually without installing the unit:

```sh
python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-minio-backup.py \
  --env-file /etc/hsoj/artifact-backup.env \
  --bucket hsoj-judge-artifacts \
  --namespace minio/hsoj-judge-artifacts \
  --manifest-db /var/lib/hsoj-backup/minio-judge-artifacts-manifest.db \
  --lock-file /run/lock/hsoj-minio-judge-artifacts-backup.lock
```

For the existing `minio` namespace, restore continues to use the bucket configured in `MINIO_CONFIG_YAML` and refuses a mismatched index unless `--target-bucket` is explicitly supplied. For the artifact namespace, restore defaults to the bucket recorded in its index. Select the artifact namespace explicitly; an explicit `--target-bucket` is available for restoring into a replacement bucket:

```sh
python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-minio-restore.py \
  --env-file /etc/hsoj/backup.env \
  --namespace minio/hsoj-judge-artifacts \
  --yes
```

An optional `--target-bucket <replacement>` can direct the restore elsewhere. Restore requires MinIO credentials with write access to its destination bucket; the artifact backup key is intentionally read-only. The pack metadata retains `hsoj-*` S3 user metadata and per-object SHA256. Restore verifies each object's bytes before uploading it, including the worker's `hsoj-sha256`, so restored objects remain usable when registration metadata is temporarily unavailable.

The main backup's default manifest is bound to its bucket and `minio` namespace. A non-default bucket or namespace requires an explicit separate `--manifest-db`; the configured main manifest path is rejected for overrides even when selected through a symlink. Existing legacy manifests without identity can still be adopted by the default main backup, but cannot be claimed by a custom namespace. Keep the artifact manifest and namespace paired during routine backup and restore.
