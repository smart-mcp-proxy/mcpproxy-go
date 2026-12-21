---
title: Let an agent set up access for other agents
sidebar_label: Agent-managed access
description: Use one administrator agent to draft profiles and issue credentials over MCP, approve what widens access yourself, and connect working agents that are confined to a profile.
---

# Let an agent set up access for other agents

Use two roles. A **setup agent** holds the administrator API key and drafts profiles, rules and credentials over MCP. **Working agents** each hold their own credential, bound to one profile, and can do only what that profile allows. You are done when a working agent is connected with a profile the setup agent wrote and you approved, and the change is in the policy history.

:::caution What the approval step covers
A widening change sent with the `policy` tool's `submit`, or with the `profiles` tool once a policy is in force, is stored as a **proposal** and waits for you, also when the agent holds the administrator key. That catches the mistakes of an agent that follows its instructions. It does not contain an agent that holds the administrator key and works against you: the same key can issue a credential for any existing profile at once (step 4) and can call the REST API, where a policy change applies without a proposal. Give the administrator key only to an agent and a machine you trust.
:::

## Before you start

- The [policy document](/features/policy) must be available in your MCPProxy version. `mcpproxy policy show` prints the policy in force; on an install with no profiles yet it prints `# revision: 0` and no document.
- The instance uses the default **`retrieve_tools`** [routing mode](/features/routing-modes). In `direct` mode `/mcp` does not list the tools this guide uses.
- `read_only_mode` and `disable_management` are off; either one blocks the setup agent's writes over MCP.
- The upstream servers the profile will name are already configured and [approved](/features/security-quarantine).
- Turn on authentication for MCP. Without it a worker could drop its credential and reach more than its profile, so issuing a credential is refused (`binding_bypassable_without_auth`):

  ```json
  { "require_mcp_auth": true }
  ```

  See [the binding guard](/features/mcp-credential-lifecycle#the-binding-guard-why-issuing-can-be-refused). This guide assumes authentication is on.

## 1. Connect the setup agent as administrator

Give the setup agent the instance API key in the `X-API-Key` header of its MCP entry for `http://127.0.0.1:8080/mcp`:

```json
{
  "mcpServers": {
    "mcpproxy-admin": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": { "X-API-Key": "<instance API key>" }
    }
  }
}
```

`mcpproxy connect` deliberately never writes this key into a client's config, so add the entry by hand, and only for the agent you use for setup. The key is full access to the REST API as well: keep that agent's config private.

**Expected:** the agent's tool list includes `policy`, `profiles` and `credentials`. A working agent never sees `profiles` or `credentials`, and sees `policy` only if its profile allows proposing (see the last section).

## 2. Let the agent draft a profile

Ask the agent in plain words, for example: *"Create a read-only profile `work-readonly` for the servers github and notion, and show me the diff before you submit."* The agent uses the `policy` tool:

| Operation | Use |
|---|---|
| `schema` | The document format. |
| `read` with `view: "full"` | The policy in force and its `revision`. |
| `validate` | Check a draft without saving. |
| `diff` | What the draft changes, labelled `narrowing` or `widening`. |
| `submit` with `base_revision` | Save it. |

A new profile needs a whole document. **A whole document replaces the entire policy**, so the agent must start from what `read` returned and add to it. Leaving out an existing profile or binding removes it. On an install at revision 0 there is nothing to keep, and the document is just the new profile:

```json
{
  "name": "policy",
  "arguments": {
    "operation": "submit",
    "base_revision": 0,
    "reason": "read-only profile for the work agents",
    "document": {
      "version": "mcpproxy.policy/v1",
      "profiles": {
        "work-readonly": {
          "title": "Work, read-only",
          "servers": ["github", "notion"],
          "max_tier": "read",
          "unannotated": "deny"
        }
      }
    }
  }
}
```

`base_revision` is the revision the agent read. If the policy changed in the meantime the submit is refused with `revision_conflict` and nothing changes; the agent reads again, rebuilds the document from the new state and retries.

**Expected:** a new profile widens access, so the answer is a proposal, not a change:

```json
{
  "label": "widening",
  "state": "pending",
  "proposal": "pp-dztdhimkze6l",
  "message": "the change widens access and needs an administrator's approval (Web UI, or `mcpproxy policy proposals approve pp-dztdhimkze6l`)"
}
```

The proposal id is different on every submit; use the one your agent got.

The [`profiles`](/features/profiles) tool (`create`, `update`, `effective_tools`, `assign`) works on one profile at a time without resending the document. Once a policy is in force its widening writes become proposals too. On an install still at revision 0 it applies the change directly, so use the `policy` tool for the first profile if you want to approve it.

## 3. Approve the proposal yourself

In the Web UI, open **Profiles**. **Proposals** lists each one with its proposer, the reason and the places it changes, and **Approve** or **Reject**. In a terminal, with your own proposal id:

```bash
mcpproxy policy proposals list
mcpproxy policy proposals show <proposal-id>
mcpproxy policy proposals approve <proposal-id>
```

For a whole-document proposal the list of changes names what is added, changed or removed (for example `add profile /profiles/work-readonly`), **not the proposed values**. Before approving, have the agent show you the document it submitted and check that the listed changes match it and nothing else is touched. After approving, read the result:

```bash
mcpproxy policy show
```

If it is not what you expected, roll back to the revision before it (step 6); after the very first revision there is none, so correct the document instead. A proposal goes stale when the policy changes before you approve it; a whole-document proposal must then be submitted again.

**Expected:** `revision 1 (widening)`, and `mcpproxy profile list` shows `work-readonly`.

A change that the classifier labels `narrowing` needs no approval; `diff` tells the agent the label beforehand. Adding a `deny` rule is the usual case: for it the agent's `submit` normally answers `{"applied": 2, "label": "narrowing", "warnings": null}` and the rule is in force at once.

## 4. Issue a credential for a working agent

The setup agent can issue the credential over MCP with the [`credentials`](/features/mcp-credential-lifecycle) tool. It is always bound to an existing profile and always has an expiry:

```json
{
  "name": "credentials",
  "arguments": {
    "operation": "create_token",
    "name": "ci-worker",
    "profile": "work-readonly",
    "expires_in": "30d",
    "purpose": "nightly issue triage"
  }
}
```

**Expected:** the result holds the secret once, with the endpoint, the header name and a ready config snippet. MCPProxy installs it nowhere: put it into the working agent's MCP config over a channel you trust. It cannot be shown again.

This step has no approval: the credential works as soon as it is issued, for whatever the profile allows. It is recorded in Activity as a `profile_change` row.

You can do the step yourself instead, with the core running:

```bash
mcpproxy token create --name ci-worker --profile work-readonly
mcpproxy connect cursor --profile work-readonly --lock      # a known client; writes its config
```

- `token create` does not run the binding guard, which is one more reason to keep `require_mcp_auth` on.
- `connect` reports `already_exists` and changes nothing when the client already has an entry. Use **Clients → Connect** in the Web UI to see the replacement before confirming it.

The binding is also written into the policy file by the running core, so the policy history shows who was bound to what and when.

## 5. Connect the working agent and check it

The working agent sends its credential as `X-API-Key` (or `Authorization: Bearer`) on `/mcp`.

**Expected:** its tool list has no `policy`, `profiles` or `credentials` tool, and `retrieve_tools` returns only tools of `github` and `notion` that the profile admits. Have it make one read call that should work, then check from your side:

```bash
mcpproxy profile show work-readonly --effective
mcpproxy activity list --token ci-worker       # an agent token
mcpproxy activity list --client cursor         # a connected client
```

A call refused by a policy rule is recorded with that rule; see [the activity log](/features/activity-log).

## 6. Change access later

For most changes the credential stays as it is: change what its profile allows, or move a client to another profile.

| You want | How |
|---|---|
| Add or remove one rule | Ask the setup agent. It sends `ops` (`add`, `replace`, `remove`) for one profile instead of a whole document. Widening waits for your approval. |
| Move a connected client to another existing profile | `mcpproxy client set-profile <client> <profile>`, or the setup agent's `profiles` `assign` with `client` and `profile`. |
| Move an agent token to another profile | Revoke it and issue a new token for the other profile. The worker needs the new secret in its config. |
| Fix a call that a policy rule refused | `mcpproxy policy suggest --from <decision-id>` lists candidate changes and `--apply N` submits one; in the Web UI, **Fix this** on the refused row in Activity. A refusal by the tier cap or the server list has no rule and no candidate: change the profile instead. |
| Stop a worker | `credentials` `revoke` with `token` or `client`, or `mcpproxy token revoke <name>`. The credential is refused on its next request. |
| Undo a change | `mcpproxy policy history`, then `mcpproxy policy rollback <revision>` to a revision listed there. The first revision cannot be rolled back to "no policy"; remove the profile instead. |

Rule and profile changes, and moving a client, apply to the working agent's next request; its config file is not touched.

## Optional: let a working agent ask for more

A profile can let the agents bound to it propose changes to their own rules:

```yaml
profiles:
  work-readonly:
    capabilities:
      policy: propose
```

Such an agent sees the `policy` tool with a narrow view:

- `read` returns its own profile only; `view: "full"` is refused.
- `submit` takes rule `ops` on its own profile only, never a whole document, a new profile or a binding.
- `suggest` works for its own calls that a policy rule refused.
- Narrowing applies at once. Widening becomes a proposal, and `proposal_status` tells the agent whether you approved it.

Adding the capability is itself a widening change. The `profiles` tool cannot set it: use a whole document, or save `mcpproxy policy show` to a file, add the capability there and run `mcpproxy policy apply <file>`.

## What the setup agent should not get

- **A shell with the `mcpproxy` CLI.** The CLI is an administrator door: `mcpproxy policy apply` takes effect without a proposal. Keep the setup agent on MCP if you want widening policy changes to wait for you.
- **The same MCP entry as a working agent.** One agent with both roles can write a profile and use the administrator key to bypass it.

## Limits

- There is no generator: the agent writes the profile from `schema` and the tool list, so read the diff.
- Rule `ops` cover rules only. A new profile, a capability or a binding needs a whole document or the `profiles` tool.
- Every submit by a caller that can see the `policy` tool, applied, proposed or refused, is a `policy_change` row in Activity, visible to administrators only.

## Reference

[Policy document](/features/policy) · [Profiles](/features/profiles) · [Credential lifecycle over MCP](/features/mcp-credential-lifecycle) · [Agent tokens](/features/agent-tokens) · [Connect clients](/features/connect-clients) · [Policy commands](/cli/policy-commands)
