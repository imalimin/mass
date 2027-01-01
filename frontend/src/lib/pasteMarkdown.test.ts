import { describe, expect, it } from 'vitest'
import { extractClipboardMarkdown, htmlToMarkdown } from './pasteMarkdown'

function makeClipboard(entries: Record<string, string>, extraTypes: string[] = []) {
  return {
    types: [...Object.keys(entries), ...extraTypes],
    getData: (type: string) => entries[type] ?? '',
  }
}

describe('pasteMarkdown', () => {
  it('converts blockquote with ordered list, bold, inline code, and nested bullets to raw markdown', () => {
    const html = `
      <html><body><!--StartFragment-->
      <blockquote>
        <p>新版规则已上线，请立即在当前主会话完成以下 5 项切换：</p>
        <ol>
          <li><p><strong>共享交易凭证</strong>：把 <code>.config/afinn-fosun-trade/</code> 下的 <code>trade.json</code> 迁移到 <code>./shared/creds/afinn-fosun/</code> 与 <code>read.json</code> 共存。</p></li>
          <li><p><strong>更新 <code>MEMORY.md</code></strong>：</p>
            <ul>
              <li>绑定账户仍为模拟盘 <code>990000000187</code>；</li>
              <li>单票上限设为 <strong>25%</strong>。</li>
            </ul>
          </li>
        </ol>
      </blockquote>
      <!--EndFragment--></body></html>
    `
    const md = extractClipboardMarkdown(makeClipboard({
      'text/html': html,
      'text/plain': '共享交易凭证：把 .config/afinn-fosun-trade/ 下的 trade.json 迁移',
    }))

    expect(md).toBe([
      '> 新版规则已上线，请立即在当前主会话完成以下 5 项切换：',
      '>',
      '> 1. **共享交易凭证**：把 `.config/afinn-fosun-trade/` 下的 `trade.json` 迁移到 `./shared/creds/afinn-fosun/` 与 `read.json` 共存。',
      '> 2. **更新 `MEMORY.md`**：',
      '>    - 绑定账户仍为模拟盘 `990000000187`；',
      '>    - 单票上限设为 **25%**。',
    ].join('\n'))
  })

  it('converts headings, links, italic, strikethrough, hr, and backticks inside inline code', () => {
    const html = `
      <h2>Summary</h2>
      <p>Check <a href="https://example.com/docs">the docs</a> with <em>italic</em>, <del>old</del>, and <code>a \`b\` c</code>.</p>
      <hr />
    `
    expect(htmlToMarkdown(html)).toBe([
      '## Summary',
      '',
      'Check [the docs](https://example.com/docs) with *italic*, ~~old~~, and ``a `b` c``.',
      '',
      '---',
    ].join('\n'))
  })

  it('converts fenced code blocks with language and strips Copy buttons', () => {
    const html = `
      <div class="code-block">
        <button>Copy</button>
        <pre><code class="language-python">def hello():\n    return "hi"\n</code></pre>
      </div>
    `
    expect(htmlToMarkdown(html)).toBe('```python\ndef hello():\n    return "hi"\n```')
  })

  it('converts GFM tables and ordered list start offsets and task lists', () => {
    const html = `
      <table>
        <thead><tr><th>字段</th><th>值</th></tr></thead>
        <tbody><tr><td><code>product_type</code></td><td><strong>6</strong></td></tr></tbody>
      </table>
      <ol start="3">
        <li>Third item</li>
        <li>Fourth item</li>
      </ol>
      <ul>
        <li><input type="checkbox" checked />Done</li>
        <li><input type="checkbox" />Todo</li>
      </ul>
    `
    expect(htmlToMarkdown(html)).toBe([
      '| 字段 | 值 |',
      '| --- | --- |',
      '| `product_type` | **6** |',
      '',
      '3. Third item',
      '4. Fourth item',
      '',
      '- [x] Done',
      '- [ ] Todo',
    ].join('\n'))
  })

  it('ignores Google Docs normal-weight <b> wrappers and supports CSS bold spans', () => {
    const html = `<b style="font-weight:normal;"><p>Hello <span style="font-weight:700">World</span></p></b>`
    expect(extractClipboardMarkdown(makeClipboard({ 'text/html': html }))).toBe('Hello **World**')
  })

  it('falls back to plain text for VS Code copies, plain HTML, or single bare inline code', () => {
    expect(extractClipboardMarkdown(makeClipboard(
      { 'text/html': '<div><strong>const</strong> x = 1</div>', 'text/plain': 'const x = 1' },
      ['vscode-editor-data'],
    ))).toBeNull()

    expect(extractClipboardMarkdown(makeClipboard({
      'text/html': '<div><span>plain line 1</span></div><div><span>plain line 2</span></div>',
      'text/plain': 'plain line 1\nplain line 2',
    }))).toBeNull()

    expect(extractClipboardMarkdown(makeClipboard({
      'text/html': '<code>omdm7zyrjrgsnmyh</code>',
      'text/plain': 'omdm7zyrjrgsnmyh',
    }))).toBeNull()

    expect(extractClipboardMarkdown(makeClipboard({
      'text/plain': '# already raw markdown',
    }))).toBeNull()
  })
})
