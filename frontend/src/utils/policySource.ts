// Spec 149 T119: line ranges in the canonical YAML that GET /policy returns,
// so the source view can highlight a profile or one of its rules. The YAML is
// read as text: a range that cannot be found is simply not highlighted.

export interface LineRange { start: number; end: number } // 1-based, inclusive

function indentOf(line: string): number {
  return line.length - line.trimStart().length
}

function unquote(s: string): string {
  const t = s.trim()
  if ((t.startsWith('"') && t.endsWith('"')) || (t.startsWith("'") && t.endsWith("'"))) return t.slice(1, -1)
  return t
}

function blockEnd(lines: string[], start: number, indent: number): number {
  let end = start
  for (let i = start + 1; i < lines.length; i++) {
    if (!lines[i].trim()) continue
    if (indentOf(lines[i]) <= indent) break
    end = i
  }
  return end
}

/** The lines of profile `name` under the top-level `profiles:` key. */
export function profileRange(yaml: string, name: string): LineRange | null {
  const lines = yaml.split('\n')
  const top = lines.findIndex(l => /^profiles:\s*$/.test(l))
  if (top < 0) return null
  for (let i = top + 1; i < lines.length; i++) {
    const l = lines[i]
    if (!l.trim()) continue
    const ind = indentOf(l)
    if (ind === 0) break
    const m = /^\s*(.+?):\s*$/.exec(l)
    if (m && unquote(m[1]) === name) return { start: i + 1, end: blockEnd(lines, i, ind) + 1 }
  }
  return null
}

/** The lines of rule `id` of profile `name` (the `- id: …` item of its `rules:` list). */
export function ruleRange(yaml: string, name: string, id: string): LineRange | null {
  const p = profileRange(yaml, name)
  if (!p) return null
  const lines = yaml.split('\n')
  for (let i = p.start - 1; i < p.end; i++) {
    const m = /^(\s*)- (.*)$/.exec(lines[i])
    if (!m) continue
    const itemIndent = m[1].length
    const end = (() => {
      let e = i
      for (let k = i + 1; k < p.end; k++) {
        if (!lines[k].trim()) continue
        const ind = indentOf(lines[k])
        if (ind < itemIndent || (ind === itemIndent && lines[k].trimStart().startsWith('- '))) break
        if (ind === itemIndent && !lines[k].trimStart().startsWith('- ')) break
        e = k
      }
      return e
    })()
    const item = [m[2], ...lines.slice(i + 1, end + 1).map(l => l.trim())]
    if (item.some(l => { const im = /^id:\s*(.+)$/.exec(l); return im ? unquote(im[1]) === id : false })) return { start: i + 1, end: end + 1 }
  }
  return null
}

export function sliceLines(yaml: string, range: LineRange): string {
  return yaml.split('\n').slice(range.start - 1, range.end).join('\n')
}
