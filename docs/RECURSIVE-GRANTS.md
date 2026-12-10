# Recursive tool grants

In `--trust strict` mode, grants match their named roots exactly by default. An
operator can opt a tool into recursive coverage after registering and discovering
its backend.

```sh
recalldock gateway grant --server my-lsp --tool symbols \
  --root /work/proj --read-only --recursive
```

`--recursive` requires `--read-only` and a concrete absolute root. The registry
stores the opt-in as `"recursive": true`. An absent or false `recursive` field
keeps exact root matching. The registry rejects recursive grants that use `*` or
have `"read_only": false`. Non-recursive read-only grants can still use `*`.

## Trust boundary

`ReadOnly` (`read_only` in the registry) records the operator's declaration and
acceptance of risk. The backend can still cause side effects during execution,
including changes to local files or external services. A backend's `readOnlyHint`
is advisory and requires independent evidence before the operator relies on the
declaration. The call root limits the gateway's grant match. Backend code runs
with its own filesystem and service permissions.

## Path matching

The grant command resolves the root and stores the resulting path. A recursive
match also requires the call root to resolve successfully on the gateway's
filesystem. Symlinks and Windows junctions match by their resolved targets, and
the gateway compares those targets with the path saved at grant creation.

A grant on `/work/proj` covers that root, `/work/proj/pkg`, and
`/work/proj/pkg/deep`. It excludes `/work`, `/work/project-other`, and a link
inside the tree that resolves outside it. Windows recursive path comparisons
ignore case and account for the volume.

Strict mode still checks the tool name, live schema hash, and any configured
session, argument, and expiry restrictions. For a stdio backend with
`cwd_from_roots`, each permitted working directory also needs an exact entry
in that list. [Gateway MCP guide](GATEWAY-MCP.md)

`gateway revoke --server ID --tool NAME` removes the server's grants for that
tool. To retain access to selected directories, issue exact grants for those
directories. Older binaries parse the registry using their known fields, so
remove any `recursive` fields before rolling back to a version that predates
this option.
