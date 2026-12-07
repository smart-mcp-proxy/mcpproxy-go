// Minimal stdio MCP server for instructions-review.spec.ts (Spec 146 PR-2).
// Its `initialize` instructions are read from the file named by INSTR_FILE on
// every start, so writing the file and restarting the server through the core
// produces a changed text. Started by scripts/run-instructions-sweep.sh.
import fs from 'node:fs'
import readline from 'node:readline'

const instructions = () => {
  try { return fs.readFileSync(process.env.INSTR_FILE, 'utf8') } catch { return '' }
}

const TOOLS = [{
  name: 'get_forecast',
  description: 'Return the weather forecast for a city.',
  inputSchema: { type: 'object', properties: { city: { type: 'string' } }, required: ['city'] },
  annotations: { readOnlyHint: true },
}]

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
      serverInfo: { name: 'instructions-fixture', version: '1.0.0' },
      instructions: instructions(),
    }
  } else if (msg.method === 'tools/list') {
    result = { tools: TOOLS }
  } else if (msg.method === 'tools/call') {
    result = { content: [{ type: 'text', text: 'sunny' }] }
  }
  process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: msg.id, result }) + '\n')
})
