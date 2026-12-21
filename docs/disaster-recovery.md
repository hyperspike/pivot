# Disaster recovery

**The forge is the source of truth, and it runs inside the cluster it manages** ([#222](https://github.com/hyperspike/pivot/issues/222)). If you lose the cluster, you lose the forge with it. pivot doesn't back up the forge, its Postgres database or its volumes. There is no recovery command yet.

## What you lose with the cluster

| Lost | Where it lived | Can it be rebuilt? |
|---|---|---|
| The `infra` repo on the forge | The forge's volume | Yes, if you have a clone (see below) |
| Pull requests, reviews, issues, users other than pivot's | The forge's Postgres database | No, without a database backup |
| The components' Helm charts | The forge's package registry ([#164](https://github.com/hyperspike/pivot/issues/164)) | Yes: they're public upstream. A new `pivot run` pushes its pinned charts again; a chart you upgraded to since has to be pulled from upstream and pushed again. Until then Argo CD can't sync that component, its own chart included. |
| The forge's signing key | A Secret forge-operator created | No. A new Forge generates a new key, which Argo CD has to be told to trust. |
| The pivot CA's private key | `pivot-ca` Secret in `cert-manager`, or OpenBao with `--secrets openbao` | No. A new run issues a new CA. |
| Apps' secrets in OpenBao, with `--secrets openbao` | OpenBao's Raft volume in `openbao`, sealed with the keys in `openbao-unseal-keys` | Only from a [Raft snapshot](https://openbao.org/docs/commands/operator/raft/#snapshot) restored into a new OpenBao, with the old unseal keys. Keep both off the cluster. See [Secrets with OpenBao](secrets.md#limits). |
| Passwords | Secrets in the pivot namespace | They're regenerated, or you pass them again with `--password-file` |
| Secrets you created by hand | Wherever you created them | Only if you kept them elsewhere (see [Secrets](day-2.md#secrets)) |

## Keep a copy of `infra` outside the cluster

The local `infra/` directory that `pivot run` created is a full clone. Keep it, and pull after every merge:

```bash
pivot proxy &
git -C infra switch main
git -C infra pull --ff-only local main
```

The `origin` remote that pivot adds, `https://<--remote>/infra/infra.git`, is the **same** in-cluster forge through its ingress, so it isn't a backup. To keep a copy somewhere else, add your own remote, for example a private GitHub repo, and push `main` to it after merging:

```bash
git -C infra remote add backup git@github.com:<you>/infra-backup.git
git -C infra push backup main
```

The repo holds no Secrets: pivot never commits passwords or keys, only public keys and certificates. It does describe your whole platform, so keep the copy private.

Having the forge push-mirror `infra` to an outside remote on every push is proposed in [#237](https://github.com/hyperspike/pivot/issues/237).

## Rebuilding on a new cluster

There's no `pivot run --recover` yet (#222). A rebuild is a fresh bootstrap, followed by your own changes carried over through a pull request:

1. **Bootstrap the new cluster** from an empty directory, with the same flags as before (`--namespace`, `--remote`, `--argocd-host`, `--user`, the `--*-version` flags):

   ```bash
   mkdir rebuild && cd rebuild
   pivot run --namespace pivot --remote git.example.com --argocd-host argocd.example.com
   ```

   This makes a new CA, new signing keys and a new `infra` repo.

2. **Find your changes** in the old clone: everything since pivot's last bootstrap commit. pivot commits as `Pivot GitOps <pivot@hyperspike.io>`:

   ```bash
   last=$(git -C old/infra log --author='pivot@hyperspike.io' -1 --format=%H)
   git -C old/infra diff --stat "$last" main
   ```

3. **Carry them over on a branch** of the new `infra`, and merge it through a pull request, as in [Day 2](day-2.md#making-a-change). Copy your own directories and edits. **Don't copy the files tied to the old cluster's keys**, or Argo CD won't trust or reach the new forge:
   - the settings pivot generated at the end of `argocd/values.yaml`: `configs.tls` and the `rootCA` in `configs.cm`'s `oidc.config` (the old CA), and `configs.gpg` (the old signing keys)
   - the key IDs in `init/init.yaml` (the old signing keys)

   Re-apply anything else in those files by hand, such as your other changes to `argocd/values.yaml`, extra ApplicationSet elements, AppProject destinations, or your own trusted keys. The chart digests in `init/init.yaml` carry over if the new bootstrap ran the same pivot release; if you'd upgraded a component since, push that chart to the new forge's registry again, as in [Upgrading a component](upgrading.md#upgrading-a-component).

4. **Recreate the Secrets** you made by hand, and any forge users, teams or settings you added outside git.

Pull request history, reviews and issues aren't recovered. Backing up the forge's database is listed as a possible task in #222. CloudNativePG, which runs it since [#249](https://github.com/hyperspike/pivot/issues/249), has declarative [backups](https://cloudnative-pg.io/documentation/current/backup/) (`Backup`, `ScheduledBackup`) that pivot doesn't configure yet. Until then, use `forgejo dump`, or `gitea dump` on Gitea.

## Related

- [Teardown](teardown.md), to remove pivot from a cluster on purpose
- [#209](https://github.com/hyperspike/pivot/issues/209), whose planned hub/spoke design keeps the hub small and managed, so that the source of truth is not on a workload cluster
