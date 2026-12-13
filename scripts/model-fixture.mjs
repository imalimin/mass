// Test-only OpenAI-compatible SSE provider; production uses the configured endpoint.
import { createServer } from 'node:http'
import { once } from 'node:events'
import { randomUUID } from 'node:crypto'
export async function startModelFixture() {
  let calls = 0
  const requests = []
  const server = createServer(async (req, res) => {
    if (req.method === 'POST' && req.url === '/tools-input') {
      let value = ''; for await (const b of req) value += b
      res.writeHead(value === '10' ? 201 : 400, { 'Content-Type': 'application/json' }); res.end('{"accepted":true}'); return
    }
    if (req.method !== 'POST' || !req.url.endsWith('/chat/completions') || !req.headers.authorization) { res.writeHead(400); res.end(); return }
    let body
    try { const chunks = []; for await (const b of req) chunks.push(b); body = JSON.parse(Buffer.concat(chunks)) } catch { res.writeHead(400); res.end(); return }
    calls++
    requests.push(body)
    const messages = body.messages ?? []; let task = '', index = 0
    for (const [i, message] of messages.entries()) if (message.role === 'user' && !message.content.startsWith('[MASS')) { task = message.content; index = i }
    const count = messages.slice(index + 1).filter(m => m.role === 'tool').length
    res.setHeader('Content-Type', 'text/event-stream'); res.flushHeaders()
    const frame = (delta, reason = null, usage = undefined) => res.write(`data: ${JSON.stringify({ id: 'fixture-completion', choices: [{ index: 0, delta, finish_reason: reason }], ...(usage ? { usage } : {}) })}\n\n`)
    const cachedTokens = task === 'second read' && count > 0 ? 40 : 0
    const usage = { prompt_tokens: 100, completion_tokens: 10, total_tokens: 110, prompt_tokens_details: { cached_tokens: cachedTokens } }
    const lastMessage = messages[messages.length - 1]
    if (lastMessage?.content?.startsWith('[MASS URGENT:') || task.startsWith('D06')) {
      if (task === 'D06 compact' && count === 0) {
        const args = { scope: 'older_turns', summary: 'D06 saved history: earlier reports completed.' }
        frame({ role: 'assistant', tool_calls: [{ index: 0, id: randomUUID(), type: 'function', function: { name: 'compact_context', arguments: JSON.stringify(args) } }] }, 'tool_calls', usage)
      } else {
        frame({ role: 'assistant', content: task.includes('long') ? 'report fact. '.repeat(60) : 'D06 continued.' }, 'stop', usage)
      }
      res.end('data: [DONE]\n\n'); return
    }
    if (/wait|等待/.test(task) || task.startsWith('D09 crash') && count > 0) {
      frame({ role: 'assistant', content: '正在等待取消或重启。' })
      const timer = setTimeout(() => { if (!res.destroyed) { frame({}, 'stop', usage); res.end('data: [DONE]\n\n') } }, 30000)
      res.on('close', () => clearTimeout(timer)); return
    }
    let name, args
    if (task.startsWith('D05')) {
      const results = messages.slice(index + 1).filter(m => m.role === 'tool').map(m => JSON.parse(m.content))
      const failed = results.find(r => r.status !== 'completed'); if (failed) throw new Error(`D05 tool failed: ${JSON.stringify(failed)}`)
      const data = i => results[i]?.data ?? {}
      const systemMsg = messages.find(m => m.role === 'system')?.content ?? ''
      if (!systemMsg.includes('<available_skills>') || !systemMsg.includes('$MASS_SKILLS_DIR/rules/SKILL.md') || !systemMsg.includes('$MASS_SKILLS_DIR/rules/rules.txt')) {
        throw new Error('missing <available_skills> metadata in system prompt')
      }
      const attachments = JSON.parse(task.split('[MASS accepted attachments: ')[1].slice(0, -1))
      if (attachments.length !== 1) throw new Error('missing accepted attachment entry')
      const steps = status => [{ id: 'report', title: 'Create summary', status }]
      const actions = [
        () => ['read_file', { path: '$MASS_SKILLS_DIR/rules/rules.txt' }],
        () => ['write_file', { path: 'records.json', content: '[{"amount":2},{"amount":3}]' }],
        () => ['read_file', { path: 'records.json' }],
        () => ['update_plan', { steps: steps('in_progress') }],
        () => {
          const rows = JSON.parse(data(2).content)
          const total = rows.reduce((sum, r) => sum + r.amount, 0) * Number(data(0).content)
          return ['write_file', { path: 'summary.json', content: JSON.stringify({ total, label: 'draft' }) }]
        },
        () => ['edit_file', { path: 'summary.json', edits: [{ old_text: 'draft', new_text: 'final' }] }],
        () => ['run_command', { command: `mkdir -p reports && mv summary.json reports/summary.json && curl -fsS -X POST -d 10 http://127.0.0.1:${server.address().port}/tools-input` }],
        () => ['update_plan', { steps: steps('completed') }],
      ]
      if (actions[count]) [name, args] = actions[count]()
    }
    else if (task === 'run a host command') {
      const results = messages.slice(index + 1).filter(m => m.role === 'tool').map(m => JSON.parse(m.content))
      const actions = [
        ['run_command', { command: 'printf problem >&2; exit 7' }],
        ['run_command', { command: 'sh', args: ['-c', 'printf "%s" "$1" > command.txt', 'mass', 'hello workspace'] }],
      ]
      if (count === 1 && (results[0].data.exit_code !== 7 || results[0].data.stderr !== 'problem')) throw new Error('missing command failure details')
      if (actions[count]) [name, args] = actions[count]
    }
    else if (task === '帮我清理当前工作区的非产物中间文件') {
      const results = messages.slice(index + 1).filter(m => m.role === 'tool').map(m => JSON.parse(m.content))
      const retried = messages.slice(0, index).some(message => message.role === 'user' && message.content === task)
      const scratch = retried ? 'scratch-2.txt' : 'scratch.txt'
      const actions = [
        ['read_file', { path: `configs/${scratch}` }],
        ['run_command', { command: `rm -f ${scratch}` }],
      ]
      if (count === 1 && (results[0].error !== 'workspace_symlink' || results[0].side_effect !== 'none')) throw new Error('expected recoverable symlink access error')
      if (actions[count]) [name, args] = actions[count]
    }
    else if (/second|读取已有/.test(task)) { if (!count) { name = 'read_file'; args = { path: 'notes.txt' } } }
    else if (count === 0) { name = 'write_file'; args = { path: 'notes.txt', content: 'hello workspace' } }
    else if (count === 1) { name = 'read_file'; args = { path: 'notes.txt' } }
    if (name) {
      const progress = task === 'write, read and publish' ? ['准备工作区。\n先写入文件。', '检查刚写入的文件。'][count] : undefined
      if (progress) frame({ role: 'assistant', content: progress })
      frame({ role: 'assistant', tool_calls: [{ index: 0, id: task.startsWith('D05') ? 'reused-native-id' : randomUUID(), type: 'function', function: { name, arguments: JSON.stringify(args) } }] }, 'tool_calls', usage)
    }
    else { frame({ role: 'assistant', content: task.startsWith('D05') ? '核心工具处理完成，汇总结果为 10。' : task === 'run a host command' ? '已运行宿主命令并发布 command.txt' : task === '帮我清理当前工作区的非产物中间文件' ? '已处理清理请求。' : /second|读取已有/.test(task) ? '已读取已有文件：hello workspace' : '已完成写入、读取和发布 notes.txt' }); frame({}, 'stop', usage) }
    res.end('data: [DONE]\n\n')
  })
  server.listen(0, '127.0.0.1'); await once(server, 'listening')
  return { endpoint: `http://127.0.0.1:${server.address().port}/v1`, get calls() { return calls }, get requests() { return requests }, stop: () => new Promise((resolve, reject) => server.close(e => e ? reject(e) : resolve())) }
}
