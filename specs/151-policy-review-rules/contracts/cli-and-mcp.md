# CLI and MCP contract: review settings

## CLI

| Command | Behaviour |
|---|---|
| `mcpproxy upstream add --trust-mode <m>` | Unchanged flags and output. With a running core the mode is written to the policy. Offline it is written to the config file and adopted at the next start (first sighting). |
| `mcpproxy upstream patch <name> --trust-mode <m\|default>` | NEW flag. `default` removes the entry. |
| `mcpproxy review settings [server]` | NEW. Prints the section, or one server's effective setting per kind with sources and the policy revision. `-o json\|yaml`. |
| `mcpproxy review settings set <server> --mode <m> [--hold k1,k2]` | NEW. Shows the diff and its label; `--yes` skips the prompt for a looser change. |
| `mcpproxy review settings set --default-mode <m> \| --enabled <bool> \| --hold k1,k2` | NEW. The global settings. |
| `mcpproxy review settings unset <server>` | NEW. Removes the entry. |
| `mcpproxy review explain <server> [--tool\|--title\|--prompt\|--skill <name>] [--instructions]` | NEW. Why the item is held or was admitted: kind, mode, source, hold, verdict, policy revision. Without a selector: the server's own admission. |
| `mcpproxy policy show\|diff\|apply\|history\|rollback\|proposals` | Carry the `review` section; the diff labels review changes. |
| `mcpproxy doctor` | Reports: hand-edited mirror fields; entries for unknown servers; servers with a kind hold (downgrade note); the one-time migration notice; `review` state `legacy` or `strict`. |

Exit codes as today; a change that became a proposal cannot happen on the CLI (the CLI is an administrator door).

## MCP

### `upstream_servers`

| Operation | Behaviour |
|---|---|
| `add` with `trust_mode` | The server is added under the mode in force for that name (its entry, else the default) and `quarantined` is derived from that mode. A stricter requested mode is applied. A looser one becomes a proposal; the result carries `"review_proposal": {"id", "requested_mode", "mode_in_force"}` and a sentence saying so. |
| `update`, `patch` with `trust_mode` | Stricter: applied. Looser: nothing changes, a proposal is created, same result block. |
| `list` | `trust_mode` as today: the entry's mode, absent without one, never the default. No new field. |
| `add_from_registry` | Takes no mode, as today. `quarantined` comes from the mode in force for that name, so an existing `auto` entry admits it. |
| `rename` | Moves the entry; refused with `review_entry_exists` when the new name has a different one. |

Scoped agent tokens stay refused for every write operation, before any proposal is considered; a refused call that carried `trust_mode` writes one `policy_change` row with outcome `refused`.

### `policy`

`submit` and `rule` operations as Spec 149. A document that changes `review`:

- from a caller that is not an administrator: refused, no proposal (FR-022);
- from an administrator credential: applied when no part is looser or widening, otherwise one proposal for the whole change.

`get` returns the `review` section to administrators only; a scoped caller's view has it removed.

### `quarantine_security`

No change. It gains no way to read or write settings.
