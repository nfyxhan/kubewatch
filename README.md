# kubewatch

Watch Kubernetes object field changes, or continuously sync one API group-version from a source cluster to a destination cluster.

## Install

```
go install github.com/nfyxhan/kubewatch@latest
```

## Watch

Kind comes from `-k` (comma-separated; empty means all kinds under the group-version). Positional args are **name substrings**, not resource types. `-n` is a **namespace substring**.

Watch Deployment status:

```
kubewatch watch --group-version apps/v1 -k deploy --path-prefix=Object,status
```

Watch specific pods by name substring:

```
kubewatch watch --group-version v1 -k po -n default podinfo-745bb5b648-8w5lf podinfo-66975d5b8c-nkvpm
```

`--tui` starts full-screen table mode (press `t` to toggle). Metrics listen on `:6666` by default (`-m`).

## Backup

Continuously reconcile one group-version from `--kubeconfig` to `--dest-kubeconfig`.

Safety: destination objects are annotated with `kubewatch.nfyxhan.github.io/backup=true` on create. Only annotated objects are updated or deleted; unmarked destination objects are skipped.

`-n` is an **exact namespace** (empty means all). Prefer dry-run first:

```
kubewatch backup \
  --kubeconfig=/path/to/src.kubeconfig \
  --dest-kubeconfig=/path/to/dst.kubeconfig \
  --group-version apps/v1 \
  -k deploy \
  --dry-run
```

Real sync:

```
kubewatch backup \
  --kubeconfig=/path/to/src.kubeconfig \
  --dest-kubeconfig=/path/to/dst.kubeconfig \
  --group-version apps/v1 \
  -k deploy
```
