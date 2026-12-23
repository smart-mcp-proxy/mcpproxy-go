---
title: "Policy Rule Editor"
sidebar_label: "Policy Rules"
description: "Edit the rules of a profile, check a call with sample arguments, and go from a refused call to a fix in the Web UI."
keywords: [web, ui, policy, rules, profiles, refusal, fix]
---

# Policy rule editor

The Profiles pages edit the [policy document](../features/policy.md) (`policy.yaml`). Everything the page writes goes through the same checks as the CLI and REST, and every save shows what changes before anything is sent.

## Editing a profile's rules

Open a profile (`/ui/profiles/<name>`). Below the profile's settings:

- **Rules** lists every rule of the profile with its id, effect and a one-line summary. **Edit** opens the rule's form: effect, the tools or tier it applies to, argument conditions (one row per argument path, with the kind of check and `optional`), an optional CEL condition and, for `limit`, the window. The server checks each field as you type and shows its message, the same text as `mcpproxy policy validate`, next to the field. A rule that uses something this version of the form cannot show is listed as source, read only, and saved unchanged.
- **Show in source** opens **Policy source**, the whole file as saved, read only, with the rule's lines marked.
- **Save** opens a dialog with the diff, whether the change narrows or widens access, and the backup notice (the previous revision stays in the history). The write carries the revision the page loaded; if the policy changed meanwhile, the save is refused and the dialog offers to reload.

**Servers** has an **All servers** choice ("including servers added later"). It saves `servers: ["*"]` and adds `all_servers` to the document's `requires`; the server list is hidden while it is on, and turning it off brings the list back. The create dialog has the same choice, and a profile card shows an **All servers** badge. See [Every server](../features/policy.md#every-server-servers-).

The Allow and Deny switches in the tool table still work: they add or remove simple rules.

## Try it

**Try it** runs a tool search under the profile as it is in the form (saved or not). **Check one tool** explains one decision with `POST /api/v1/policy/explain`:

- With the **Sample arguments** field empty, it answers whether the tool is listed, and names rules whose result depends on the arguments.
- With a JSON object (for example `{"repo": "acme/api"}`), it decides that call and names the deciding rule, the argument and check that decided, the revision, and any other rule that matched. `{}` is a call with no arguments.

The sample arguments are sent only in the body of that request and are not stored.

## From a refused call to a fix

A call refused by a policy rule appears in [Activity](./activity-log.md#refusals-by-a-policy-rule) with the rule's id, the policy revision and the rule's source as it was then.

- **Open the rule** goes to `/ui/profiles/<name>?rule=<id>&revision=<n>`: the editor opens with that rule's form open and its lines marked in the source. When the link is to an older revision, the rule as it was is shown above the list with whether the current policy differs; when the rule is no longer in the profile, the page says so.
- **Fix this** asks `POST /api/v1/policy/suggest` for changes that would let the same call pass. Each one was checked by the server against every gate, not only the policy. Choose one and it opens in the rule form, already filled in; you can change it (the page then says it is no longer the checked fix). **Review and save** shows the diff and the backup notice, then saves with the suggestion's base revision. When no change would help, the dialog says why (for example the stored arguments were masked or cut).

A call a rule let through links to its rule in the same way, from its details in Activity and in a session's timeline; it has no **Fix this**.

A widening change made by a caller who may only propose (`capabilities.policy: propose`) is stored as a proposal instead and waits for an administrator.

## Proposals and history

The Profiles page (`/ui/profiles`) lists **Proposals** with their diff and proposer, and **Approve**, **Reject** and **Rebase**, and the **Policy history** with each revision's diff and source and **Roll back to this**. `/ui/profiles?revision=<n>` opens that revision's diff and `/ui/profiles?proposal=<id>` that proposal; the Activity page links there from a policy change.
