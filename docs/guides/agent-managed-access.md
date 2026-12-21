---
title: Let an agent set up access for other agents
sidebar_label: Agent-managed access
description: Use one administrator agent to draft profiles and issue credentials over MCP, approve what widens access yourself, and connect working agents that are confined to a profile.
---

# Let an agent set up access for other agents

Use two roles. A **setup agent** holds the administrator API key and drafts profiles, rules and credentials over MCP. **Working agents** each hold their own credential, bound to one profile, and can do only what that profile allows. You are done when a working agent is connected with a profile the setup agent wrote and you approved, and the change is in the policy history.

The setup agent cannot widen access by itself: over MCP, every change that widens access is stored as a **proposal** and waits for you, also when the agent holds the administrator key.

## Before you start

- The [policy document](/features/policy) must be available in your MCPProxy version. `mcpproxy policy show` prints the policy in force, or an empty one on a fresh install.
- The upstream servers the profile will name are already configured and [approved](/features/security-quarantine).
- Turn on authentication for MCP. Without it a worker could drop its credential and reach more than its profile, so issuing a credential is refused (`binding_bypassable_without_auth`):

  ```json
  { "require_mcp_auth": true }
  ```

  Setting a confining `anonymous_profile` instead works too. See [the binding guard](/features/mcp-credential-lifecycle#the-binding-guard-why-issuing-can-be-refused).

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

**Expected:** the agent's tool list includes `policy`, `profiles` and `credentials`. Working agents never see these three.

## 2. Let the agent draft a profile

Ask the agent in plain words, for example: *"Create a read-only profile `work-readonly` for the servers github and notion, and show me the diff before you submit."* The agent uses the `policy` tool:

| Operation | Use |
|---|---|
| `schema` | The document format. |
| `read` with `view: "full"` | The policy in force and its `revision`. |
| `validate` | Check a draft without saving. |
| `diff` | What the draft changes, labelled `narrowing` or `widening`. |
| `submit` with `base_revision` | Save it. |

A whole document for a new profile:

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

`base_revision` is the revision the agent read. If the policy changed in the meantime the submit is refused with `revision_conflict` and nothing changes; the agent reads again and retries.

**Expected:** a new profile widens access, so the answer is a proposal, not a change:

```json
{
  "label": "widening",
  "state": "pending",
  "proposal": "pp-dztdhimkze6l",
  "message": "the change widens access and needs an administrator's approval (Web UI, or `mcpproxy policy proposals approve pp-dztdhimkze6l`)"
}
```

The [`profiles`](/features/profiles) tool (`create`, `update`, `effective_tools`, `assign`) does the same job one profile at a time, and its widening writes become proposals in the same way.

## 3. Approve the proposal yourself

In the Web UI, open **Profiles**. **Proposals** lists each one with its diff, its proposer and the reason, and **Approve** or **Reject**. In a terminal:

```bash
mcpproxy policy proposals list
mcpproxy policy proposals show pp-dztdhimkze6l
mcpproxy policy proposals approve pp-dztdhimkze6l
```

Read the diff before approving: it is the only step where a person checks what the agent wrote.

**Expected:** `revision 1 (widening)`, and `mcpproxy profile list` shows `work-readonly`.

A change that only takes access away, such as a new `deny` rule, needs no approval. The agent's `submit` answers `{"applied": 2, "label": "narrowing"}` and the rule is in force at once.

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

You can do the same step yourself instead:

```bash
mcpproxy connect cursor --profile work-readonly --lock      # a known client; writes its config
mcpproxy token create --name ci-worker --profile work-readonly
```

Either way the binding is also written into the policy file, so the policy history shows who was bound to what and when.

## 5. Connect the working agent and check it

The working agent sends its credential as `X-API-Key` (or `Authorization: Bearer`) on `/mcp`.

**Expected:** its tool list has no `policy`, `profiles` or `credentials` tool, and `retrieve_tools` returns only tools of `github` and `notion` that the profile admits. Check from your side:

```bash
mcpproxy profile show work-readonly --effective
mcpproxy activity list --token ci-worker
```

A refused call is recorded with the rule that refused it; see [the activity log](/features/activity-log).

## 6. Change access later

Do not replace the credential. Change what its profile allows, or move it:

| You want | How |
|---|---|
| Add or remove one rule | Ask the setup agent. It sends `ops` (`add`, `replace`, `remove`) for one profile instead of a whole document. Widening waits for your approval. |
| Move a client to another profile | `mcpproxy client set-profile cursor work-full`, or the setup agent's `profiles` `assign`. |
| Fix a refused call | `mcpproxy policy suggest --from <decision-id>`, or **Fix this** on the refused row in Activity. |
| Stop a worker | `credentials` `revoke`, or `mcpproxy token revoke <name>`. It is refused on its next request. |
| Undo a change | `mcpproxy policy history`, then `mcpproxy policy rollback <revision>`. |

Changes apply to a working agent's next request; its config file is not touched.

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
- `suggest` works for its own refused calls.
- Narrowing applies at once. Widening becomes a proposal, and `proposal_status` tells the agent whether you approved it.

Adding the capability is itself a widening change.

## What the setup agent should not get

- **A shell with the `mcpproxy` CLI.** The CLI is an administrator door: `mcpproxy policy apply` takes effect without a proposal. Keep the setup agent on MCP if you want to approve every widening change.
- **The same MCP entry as a working agent.** One agent with both roles can write a profile and use the administrator key to bypass it.

## Limits

- There is no generator: the agent writes the profile from `schema` and the tool list, so read the diff.
- Rule `ops` cover rules only. A new profile, a capability or a binding needs a whole document or the `profiles` tool.
- Every submit, applied, proposed or refused, is a `policy_change` row in Activity, visible to administrators only.

## Reference

[Policy document](/features/policy) · [Profiles](/features/profiles) · [Credential lifecycle over MCP](/features/mcp-credential-lifecycle) · [Agent tokens](/features/agent-tokens) · [Connect clients](/features/connect-clients) · [Policy commands](/cli/policy-commands)
