import { execFileSync } from 'node:child_process'
import { join } from 'node:path'

const internalLines = execFileSync('sh', ['scripts/go.sh', 'list', '-f', '{{.ImportPath}} {{join .Imports " "}}', './internal/...'], { encoding: 'utf8' }).trim().split('\n').filter(Boolean)
const internalPrefix = 'github.com/imalimin/mass/internal/'
for (const line of internalLines) {
  const [name, ...imports] = line.split(' ')
  const local = name.slice(internalPrefix.length)
  const core = /^(domain|runtime|journal|resource)(\/|$)/.test(local)
  if (core && imports.some(value => /internal\/(adapter|transport|bootstrap)(\/|$)/.test(value))) throw new Error(`Core imports an outer adapter: ${name}`)
  if (local.startsWith('domain') && imports.some(value => value.startsWith(internalPrefix) && !value.startsWith(`${internalPrefix}domain`))) throw new Error(`Domain imports application packages: ${name}`)
  if (local.startsWith('runtime/')) {
    const allowed = local === 'runtime/context/planner' ? ['runtime/context/projector'] : []
    if (imports.some(value => value.startsWith(`${internalPrefix}runtime/`) && !allowed.includes(value.slice(internalPrefix.length)))) throw new Error(`Runtime dependency violates consumer boundaries: ${name}`)
    if (imports.some(value => /github.com\/(cloudwego|volcengine)\//.test(value))) throw new Error(`Runtime imports provider SDK: ${name}`)
  }
  if (/^(journal|resource|app)(\/|$)/.test(local) && imports.some(value => value.startsWith(`${internalPrefix}runtime/`))) throw new Error(`Management/shared service imports execution implementation: ${name}`)
  if (local === 'runtime') throw new Error('runtime is an organization directory, not a monolithic package')
}

const pkgLines = execFileSync('sh', ['scripts/go.sh', 'list', '-f', '{{.ImportPath}} {{join .Deps " "}}', './pkg/...'], { encoding: 'utf8' }).trim().split('\n').filter(Boolean)
for (const line of pkgLines) {
  const [name, ...deps] = line.split(' ')
  if (deps.some(value => value.startsWith(internalPrefix))) throw new Error(`pkg/harness imports internal package: ${name}`)
  if (deps.some(value => /github.com\/(go-sql-driver\/mysql|pressly\/goose|volcengine\/ve-tos-golang-sdk|ag-ui-protocol)/.test(value))) throw new Error(`pkg/harness imports forbidden platform dependency: ${name}`)
  const isArkLeaf = name === 'github.com/imalimin/mass/pkg/harness/provider/ark' || name.startsWith('github.com/imalimin/mass/pkg/harness/provider/ark/')
  if (!isArkLeaf && deps.some(value => /github.com\/(cloudwego|volcengine)\//.test(value))) throw new Error(`Core pkg/harness imports cloud provider SDK: ${name}`)
}

const root = execFileSync('sh', ['scripts/go.sh', 'env', 'GOROOT'], { encoding: 'utf8' }).trim()
const sources = execFileSync('sh', ['scripts/go.sh', 'list', '-f', '{{.Dir}}|{{join .GoFiles ","}}|{{join .TestGoFiles ","}}|{{join .XTestGoFiles ","}}', './cmd/...', './pkg/...', './internal/...', './db/...', './tests/...', './scripts/...'], { encoding: 'utf8' }).trim().split('\n').flatMap(line => {
  const [directory, ...groups] = line.split('|')
  return groups.flatMap(group => group.split(',').filter(Boolean).map(file => join(directory, file)))
})
const unformatted = execFileSync(join(root, 'bin/gofmt'), ['-l', ...sources], { encoding: 'utf8' }).trim()
if (unformatted) throw new Error(`Run make fmt:\n${unformatted}`)
