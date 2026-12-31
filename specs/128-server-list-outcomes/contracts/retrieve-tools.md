# Contract: `retrieve_tools`

With at least one unavailable server in reach the response object starts with:

```json
{
  "unavailable_servers": [
    {"server": "jira", "status": "sign_in_required", "message": "Ask the user to sign in to this server in MCPProxy."}
  ],
  "unavailable_servers_more": 3,
  "usage_instructions": "...",
  "...": "the other keys as today, sorted"
}
```

- `unavailable_servers_more` is absent when 0.
- With zero tools, `usage_instructions` starts with the zero-result sentence.
- No unavailable server in reach, or either switch off: the bytes are those of the previous release.
- With the `server` selector, only that server can appear. Unknown and out-of-reach names give no key.
- Over `tool_response_limit`: tools are cut first, then entries from the end, which
  `unavailable_servers_more` then counts. The delivered text holds the array, the count and the sentence
  complete, whenever the limit can hold at least one entry.
