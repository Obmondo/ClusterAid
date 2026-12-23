# E2E tests

- `e2e/prompt`: the interactive prompt, driven in a pseudo-terminal.
- `e2e/local` (build tag `e2e_local`): local k0s and K3D clusters on a throwaway machine, run by
  `.github/workflows/e2e-local.yaml`. They need the services in `e2e/compose`:

  ```sh
  docker compose -f e2e/compose/docker-compose.yaml up -d --wait
  ```

## Gitea

Holds each cluster's kubeaid-config repository. clusteraid pushes to it and Argo CD clones from it
over SSH on port 2222; its API is on <https://localhost:3000>.

## RustFS

An S3 store outside the clusters, which survives deleting them: disaster-recovery tests keep Sealed
Secrets key backups and CloudNativePG (barman) backups in it. It listens on port 9000
(`E2E_S3_PORT` changes it, for both compose and the tests), with path-style addressing and any
region, and is healthy once its buckets `e2e-backups` and `e2e-sealed-secrets` exist. Clusters
reach it on the host's address, like Gitea. RustFS refuses server-side encryption, which barman
asks for (`encryption: AES256`), unless `RUSTFS_SSE_S3_MASTER_KEY` holds a base64-encoded 32-byte
key, so the compose file sets a fixed test key. `TestLocalS3Store` checks all of this in a second:

```sh
go test -tags e2e_local -run '^TestLocalS3Store$' ./e2e/local/
```
