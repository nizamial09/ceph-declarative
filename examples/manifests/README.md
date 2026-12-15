# Split manifest example

This directory shows a single cluster described across focused files instead of one large manifest.
`cephdecl apply -f <dir>` walks a directory for `.yaml`/`.yml` files (recursively, in lexical order),
skipping hidden files and anything that is not YAML — so this `README.md` is ignored by `-f`.

```
cluster.yaml        # ClusterSpec (exactly one across all loaded files)
hosts.yaml          # HostSpec entries
services.yaml       # ServiceSpec entries (osd, rgw)
rgw/accounts.yaml   # RGWAccount
rgw/users.yaml      # RGWAccountUser (root + non-root) and a standalone RGWUser
rgw/buckets.yaml    # RGWBucket (basic + Object Lock / quota)
```

## Apply patterns

**1. Full cluster from the whole folder.** Order between files does not matter — all documents are
merged, validated together, then reconciled in dependency order:

```sh
cephdecl apply -f examples/manifests/
```

**2. Day-2 resources only, against an existing cluster.** Apply just the RGW resources, targeting a
cluster by FSID (no `ClusterSpec` is loaded, so bootstrap is skipped and the live FSID is verified):

```sh
cephdecl apply -f examples/manifests/rgw/ --fsid 588a44b8-db80-4573-820f-b2f4c4d0268a
```

**3. Standalone pinned file.** A self-contained Day-2 manifest that pins the cluster with
`kind: ClusterRef` (see `../standalone/day2-rgw.yaml`), so no `--fsid` is needed:

```sh
cephdecl apply -f examples/standalone/day2-rgw.yaml
```

You can also combine inputs, e.g. `-f cluster.yaml -f rgw/` — paths are repeatable and may mix files
and directories.
