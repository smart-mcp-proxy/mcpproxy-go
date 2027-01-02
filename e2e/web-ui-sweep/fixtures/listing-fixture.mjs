// Minimal stdio MCP server for tool-listing-fields.spec.ts (Spec 137 PR-4):
// its tools set every listing field. Started by scripts/run-tool-listing-sweep.sh.
import readline from 'node:readline'

const inputSchema = { type: 'object', properties: { id: { type: 'string' } } }
const SVG = `data:image/svg+xml;base64,${Buffer.from('<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24"><circle cx="12" cy="12" r="10" fill="teal"/></svg>').toString('base64')}`
const TOOLS = [
  { name: 'embedded_icon', title: 'Look up an item', description: 'Return one item.', inputSchema, annotations: { title: 'Item lookup', readOnlyHint: true }, icons: [{ src: SVG, mimeType: 'image/svg+xml' }] },
  { name: 'remote_icon', title: 'List items', description: 'Return all items.', inputSchema, annotations: { readOnlyHint: true }, icons: [{ src: 'https://icons.example.test/list.png', mimeType: 'image/png' }], defer_loading: true },
  { name: 'needs_tasks', description: 'Export every item.', inputSchema, annotations: { readOnlyHint: true }, execution: { taskSupport: 'required' }, icons: [{ src: 'http://icons.example.test/plain.png' }] },
  { name: 'bad_title', title: 'T'.repeat(300), description: 'Count the items.', inputSchema, annotations: { readOnlyHint: true } },
]

const rl = readline.createInterface({ input: process.stdin })
rl.on('line', line => {
  line = line.trim()
  if (!line) return
  let msg
  try { msg = JSON.parse(line) } catch { return }
  if (!('id' in msg)) return
  let result = {}
  if (msg.method === 'initialize') {
    result = {
      protocolVersion: msg.params?.protocolVersion ?? '2025-06-18',
      capabilities: { tools: {} },
      serverInfo: { name: 'listing-fixture', version: '1.0.0' },
    }
  } else if (msg.method === 'tools/list') {
    result = { tools: TOOLS }
  } else if (msg.method === 'tools/call') {
    result = { content: [{ type: 'text', text: 'ok' }] }
  }
  process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: msg.id, result }) + '\n')
})
