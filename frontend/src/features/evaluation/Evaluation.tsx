import { useEffect, useRef, useState } from 'react'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, Navigate, Route, Routes, useLocation, useNavigate, useParams, useSearchParams } from 'react-router-dom'
import { agentSessionsPath, spacePath } from '../../app/routes'
import { FormDialog } from '../../components/FormDialog'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { WorkspaceListTable, WorkspaceListToolbar } from '../../components/WorkspaceList'
import { list, request, type Schema } from '../../lib/api'
import { DatasetEditor } from './DatasetEditor'
import { parseImportedDatasetFile } from './datasetImport'
import './evaluation.css'

type Dataset = Schema['EvaluationDataset']
type Case = Schema['EvaluationCase']
type Experiment = Schema['EvaluationExperiment']
type Progress = Schema['EvaluationProgress']
const labels: Record<string, string> = { queued: '排队中', running: '执行中', completed: '已结束', interrupted: '已中断', pending: '待执行', active: '执行中', succeeded: '成功', failed: '失败', unavailable: '进度已丢失' }
const newRequestKey = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('')
const maxPersistedConcurrency = 65_535
const evaluationDateTime = new Intl.DateTimeFormat('sv-SE', {
  year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
})
const successRate = new Intl.NumberFormat('zh-CN', { style: 'percent', maximumFractionDigits: 1 })
const countTurns = (cases?: Case[]) => (cases ?? []).reduce((n, c) => n + c.turns.length, 0)
const errorText = (error: unknown) => error instanceof Error ? error.message : ''
export function Evaluation({ workspace }: { workspace: Schema['Space'] }) {
  const location = useLocation(), space = workspace.id
  return <div className="evaluation-workspace">
    <Routes><Route index element={<Navigate to="datasets" replace />} /><Route path="datasets" element={<Datasets workspace={workspace} />} />
      <Route path="datasets/new" element={<DatasetEditor key={space + '/new'} space={space} />} />
      <Route path="datasets/:datasetId" element={<DatasetEditor key={space + location.pathname} space={space} />} />
      <Route path="experiments" element={<Experiments workspace={workspace} />} />
      <Route path="experiments/:experimentId" element={<ExperimentDetail space={space} />} />
      <Route path="*" element={<p>测评页面不存在。</p>} /></Routes>
  </div>
}
function Datasets({ workspace }: { workspace: Schema['Space'] }) {
  const space = workspace.id, base = `/spaces/${space}/evaluation`, path = spacePath(space, 'evaluation/datasets')
  const client = useQueryClient(), navigate = useNavigate(), { showSnackbar } = useSnackbar()
  const importInput = useRef<HTMLInputElement>(null)
  const datasets = useQuery({ queryKey: ['private', space, 'evaluation', 'datasets'], queryFn: ({ signal }) => list<Dataset>(`${base}/datasets`, signal) })
  const importDataset = useMutation({
    mutationFn: async (file: File) => {
      if (file.size > 2 * 1024 * 1024) throw new Error('JSON 文件不能超过 2 MB。')
      const raw = await file.text()
      const parsed = parseImportedDatasetFile(file.name, raw)
      if (parsed.error || !parsed.input) throw new Error(parsed.error || '无法解析评测集 JSON 文件。')
      return request<Dataset>(`${base}/datasets`, 'POST', parsed.input)
    },
    onSuccess: created => {
      client.setQueryData(['private', space, 'evaluation', 'dataset', created.id, null], created)
      void client.invalidateQueries({ queryKey: ['private', space, 'evaluation', 'datasets'] })
      showSnackbar({
        title: `已导入评测集「${created.name}」v1`,
        detail: `${created.case_count} 条用例`,
        icon: 'check',
      })
      navigate(`${path}/${created.id}`)
    },
    onError: error => {
      showSnackbar({
        title: '导入评测集失败',
        detail: errorText(error),
        icon: 'alert',
        role: 'alert',
        durationMs: 6000,
      })
    },
  })
  return <section aria-label="评测集">
    <WorkspaceListToolbar space={workspace} name="评测集">
      <button type="button" className="secondary" disabled={importDataset.isPending} onClick={() => importInput.current?.click()}>
        <Icon name={importDataset.isPending ? 'loader' : 'upload'} className={importDataset.isPending ? 'icon-spin' : undefined} />
        {importDataset.isPending ? '正在导入…' : '导入 JSON'}
      </button>
      <Link className="primary-link" to={`${path}/new`}><Icon name="plus" />新建评测集</Link>
    </WorkspaceListToolbar>
    <input
      ref={importInput}
      type="file"
      accept=".json,.jsonl,application/json"
      aria-label="评测集 JSON 文件"
      hidden
      onChange={event => {
        const file = event.currentTarget.files?.[0]
        event.currentTarget.value = ''
        if (file) importDataset.mutate(file)
      }}
    />
    {datasets.isPending && <p role="status">正在读取评测集…</p>}
    {[datasets.error, importDataset.error].filter(Boolean).map((error, i) => <p role="alert" key={i}>{errorText(error)}</p>)}
    {datasets.data?.length === 0 && <p className="muted">创建第一份评测集，或直接点击右上角「导入 JSON」从文件导入。</p>}
    {!!datasets.data?.length && <WorkspaceListTable label="评测集列表" className="dataset-list-table"
      columns={['名称', '当前版本', '用例数', '保存时间']}>
      {datasets.data.map(d => <tr key={d.id}>
        <td><Link className="workspace-list-name" to={`${path}/${d.id}`}>{d.name}</Link></td>
        <td>v{d.version}</td>
        <td>{d.case_count}</td>
        <td><time dateTime={d.saved_at}>{evaluationDateTime.format(new Date(d.saved_at))}</time></td>
      </tr>)}
    </WorkspaceListTable>}
  </section>
}
function Experiments({ workspace }: { workspace: Schema['Space'] }) {
  const space = workspace.id, base = `/spaces/${space}/evaluation`, path = spacePath(space, 'evaluation/experiments')
  const [searchParams, setSearchParams] = useSearchParams()
  const preselectedDataset = searchParams.get('dataset') ?? ''
  const client = useQueryClient(), navigate = useNavigate(), { showSnackbar } = useSnackbar()
  const [creating, setCreating] = useState(!!preselectedDataset)
  const [datasetID, setDatasetID] = useState(preselectedDataset), [agentID, setAgentID] = useState(''), [versionID, setVersionID] = useState(''), [concurrency, setConcurrency] = useState('1')
  useEffect(() => {
    if (!preselectedDataset) return
    setDatasetID(preselectedDataset)
    setCreating(true)
    setSearchParams({}, { replace: true })
  }, [preselectedDataset, setSearchParams])
  const datasets = useQuery({ queryKey: ['private', space, 'evaluation', 'datasets'], queryFn: ({ signal }) => list<Dataset>(`${base}/datasets`, signal), enabled: creating })
  const agents = useQuery({ queryKey: ['private', space, 'evaluation', 'agents'], queryFn: ({ signal }) => list<Schema['Definition']>(`/spaces/${space}/agents`, signal), enabled: creating })
  const experiments = useQuery({ queryKey: ['private', space, 'evaluation', 'experiments'], queryFn: ({ signal }) => list<Experiment>(`${base}/experiments`, signal), refetchInterval: q => q.state.error ? false : 3000 })
  const versions = useQuery({ queryKey: ['private', space, 'evaluation', 'versions', agentID], queryFn: ({ signal }) => list<Schema['DefinitionVersion']>(`/spaces/${space}/agents/${agentID}/versions`, signal), enabled: creating && !!agentID })
  const selected = datasets.data?.find(d => d.id === datasetID)
  const preview = useQuery({ queryKey: ['private', space, 'evaluation', 'dataset', datasetID, null], queryFn: ({ signal }) => request<Dataset>(`${base}/datasets/${datasetID}`, 'GET', undefined, signal), enabled: creating && !!datasetID })
  const requestKey = useRef<string | null>(null)
  const launch = useMutation({
    mutationFn: () => {
      requestKey.current ??= newRequestKey()
      // The API value fits the existing storage type. This ceiling exceeds the
      // maximum dataset size, so larger inputs still run every case in parallel.
      return request<Experiment>(`${base}/experiments`, 'POST', {
        dataset_id: datasetID,
        agent_id: agentID,
        agent_version_id: versionID,
        concurrency: Math.min(Number(concurrency), maxPersistedConcurrency),
        idempotency_key: requestKey.current,
      })
    },
    onSuccess: experiment => {
      requestKey.current = null
      void client.invalidateQueries({ queryKey: ['private', space, 'evaluation', 'experiments'] })
      showSnackbar({ title: '已发起评测实验', detail: experiment.id, icon: 'rocket' })
      navigate(`${path}/${experiment.id}`)
    },
  })
  const change = () => { requestKey.current = null; launch.reset() }
  return <section aria-label="实验">
    <WorkspaceListToolbar space={workspace} name="实验">
      <button type="button" onClick={() => setCreating(true)}><Icon name="plus" />发起实验</button>
    </WorkspaceListToolbar>
    {experiments.error && <p role="alert">{experiments.error.message}</p>}{experiments.isPending && <p role="status">正在读取实验…</p>}
    {experiments.data?.length === 0 && <p className="muted">还没有实验。</p>}
    {!!experiments.data?.length && <WorkspaceListTable label="实验列表" className="experiment-list-table"
      columns={['实验', '评测集名称', '创建时间', '状态', '进度', '成功率']}>
      {[...experiments.data].sort((a, b) => b.created_at.localeCompare(a.created_at)).map(v => {
        const finished = v.succeeded + v.failed
        return <tr key={v.id}>
          <td><Link className="workspace-list-name" to={`${path}/${v.id}`}>{v.id}</Link></td>
          <td>{v.dataset_name || v.dataset_id}</td>
          <td><time dateTime={v.created_at}>{evaluationDateTime.format(new Date(v.created_at))}</time></td>
          <td>{labels[v.status]}</td>
          <td>{finished} / {v.case_count}</td>
          <td>{finished ? successRate.format(v.succeeded / finished) : '—'}</td>
        </tr>
      })}
    </WorkspaceListTable>}
    {creating && <FormDialog title="发起实验" pending={launch.isPending} close={() => setCreating(false)}>{dismiss =>
      <form onSubmit={e => { e.preventDefault(); if (!launch.isPending) launch.mutate() }}>
        <fieldset disabled={launch.isPending}>
          <div className="evaluation-form-grid">
            <label>评测集
              <select aria-label="评测集" required autoFocus value={datasetID} onChange={e => { change(); setDatasetID(e.target.value) }}>
                <option value="">选择评测集</option>
                {datasets.data?.map(d => <option key={d.id} value={d.id} disabled={d.case_count === 0}>{d.name} · v{d.version} · {d.case_count} 条用例</option>)}
              </select>
            </label>
            <label>Agent
              <select aria-label="Agent" required value={agentID} onChange={e => { change(); setAgentID(e.target.value); setVersionID('') }}>
                <option value="">选择 Agent</option>
                {agents.data?.filter(a => !a.archived).map(a => <option key={a.id} value={a.id}>{a.name}</option>)}
              </select>
            </label>
            <label>发布版本
              <select aria-label="发布版本" required value={versionID} disabled={!agentID || versions.isPending} onChange={e => { change(); setVersionID(e.target.value) }}>
                <option value="">选择发布版本</option>
                {versions.data?.filter(v => !v.archived && !v.debug).map(v => <option key={v.id} value={v.id}>{v.label}</option>)}
              </select>
            </label>
            <label>并发用例数
              <input inputMode="numeric" pattern="0*[1-9][0-9]*" title="请输入大于 0 的整数" required value={concurrency} onChange={e => { change(); setConcurrency(e.target.value) }} />
            </label>
          </div>
          {selected && <p className="muted">使用发起时的最新保存版本 · {selected.case_count} 条用例 · {countTurns(preview.data?.cases)} 轮输入。</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" onClick={dismiss}><Icon name="close" />取消</button>
            <button disabled={!datasetID || !agentID || !versionID || launch.isPending}><Icon name="play" />{launch.isPending ? '正在发起…' : '发起实验'}</button>
          </div>
        </fieldset>
        {[datasets.error, agents.error, versions.error, preview.error, launch.error].filter(Boolean).map((e, i) => <p role="alert" key={i}>{errorText(e)}</p>)}
      </form>
    }</FormDialog>}
  </section>
}
const metricNames = ['input_tokens', 'input_cached_tokens', 'output_tokens', 'reasoning_tokens', 'duration_ms', 'step_count'] as const
const metricLabels = ['输入 Token', '缓存输入 Token', '输出 Token', '推理 Token', '耗时 ms', '模型步骤']
function ExperimentDetail({ space }: { space: string }) {
  const { experimentId = '' } = useParams(), base = `/spaces/${space}/evaluation/experiments/${experimentId}`
  const experiment = useQuery({ queryKey: ['private', space, 'evaluation', 'experiment', experimentId], queryFn: ({ signal }) => request<Experiment>(base, 'GET', undefined, signal), refetchInterval: q => q.state.error || ['completed', 'interrupted'].includes(q.state.data?.status ?? '') ? false : 1500 })
  const v = experiment.data, progress = v?.result ?? v?.case_progress
  const activeRuns = Object.values(progress ?? {}).filter(p => p.status === 'active' && p.run_ids.length > 0).map(p => p.run_ids[p.run_ids.length - 1])
  const runs = useQueries({ queries: activeRuns.map(id => ({ queryKey: ['private', space, 'evaluation', 'run', id],
    queryFn: ({ signal }: { signal: AbortSignal }) => request<Schema['RuntimeRun']>(`/spaces/${space}/runs/${id}`, 'GET', undefined, signal),
    refetchInterval: 1500 })) })
  const succeeded = new Set(runs.flatMap(q => q.data?.status === 'succeeded' ? [q.data.id] : []))
  const dataset = useQuery({ queryKey: ['private', space, 'evaluation', 'frozen', v?.dataset_id, v?.dataset_version], queryFn: ({ signal }) => request<Dataset>(`/spaces/${space}/evaluation/datasets/${v!.dataset_id}/versions/${v!.dataset_version}`, 'GET', undefined, signal), enabled: !!v })
  const [expanded, setExpanded] = useState<number | null>(null)
  if (experiment.isPending) return <p role="status">正在读取实验…</p>
  if (experiment.error) return <p role="alert">{experiment.error.message}</p>
  if (!v) return null
  return <section className="panel"><div className="evaluation-toolbar"><h2>实验 · {labels[v.status]}</h2><Link to={spacePath(space, 'evaluation/experiments')}>返回实验列表</Link></div>
    <p><code>{v.id}</code></p><p>评测集：<Link to={`${spacePath(space, `evaluation/datasets/${v.dataset_id}`)}?version=${v.dataset_version}`}>{dataset.data?.name ?? v.dataset_name ?? v.dataset_id} · v{v.dataset_version}</Link> · 并发 {v.concurrency} · Agent <code>{v.agent_id}</code> · 版本 <code>{v.agent_version_id}</code></p>
    <p role="status">成功 {v.succeeded} · 失败 {v.failed} · 未完成 {v.case_count - v.succeeded - v.failed}</p>
    {v.status === 'interrupted' && <p className="error">实验已中断，未保存的过程数据不可用。请从实验列表发起新的实验。</p>}{dataset.error && <p role="alert">{dataset.error.message}</p>}
    <div className="evaluation-table"><table><thead><tr><th>用例</th><th>状态</th><th>已受理 / 成功 / 总轮次</th>{metricLabels.map(label => <th key={label}>{label}</th>)}<th>回放</th></tr></thead><tbody>{dataset.data?.cases?.map((c, i) => {
      const p = progress?.[String(i + 1)], turns = p?.run_ids.length ?? 0
      const complete = completedTurns(p, succeeded.has(p?.run_ids[p.run_ids.length - 1] ?? ''))
      return <tr key={i}><td><button className="text-link" onClick={() => setExpanded(expanded === i ? null : i)}>用例 {i + 1}</button></td><td>{labels[p?.status ?? (v.status === 'interrupted' ? 'unavailable' : 'pending')]}{p?.failure_code && <small>{p.failure_stage !== 'create_session' && <>第 {p.failure_stage === 'submit_run' ? turns + 1 : turns} 轮 · </>}{p.failure_stage} · {p.failure_code}</small>}</td><td>{turns} / {complete} / {c.turns.length}</td>{metricNames.map(name => <td key={name}>{p?.[name] ?? '—'}</td>)}<td>{p?.session_id && <Link to={agentSessionsPath(space, v.agent_id, p.session_id)}>查看会话</Link>}</td></tr>
    })}</tbody></table></div>
    {expanded !== null && dataset.data?.cases?.[expanded] && <div className="evaluation-case"><h3>用例 {expanded + 1} · 输入与运行</h3>{dataset.data.cases[expanded].turns.map((t, i) => {
      const p = progress?.[String(expanded + 1)], run = p?.run_ids[i]
      return <div className="evaluation-turn" key={i}><strong>第 {i + 1} 轮</strong><pre>{t.content.map(part => part.type === 'text' ? part.text : JSON.stringify(part)).join('\n')}</pre>{run && p?.session_id ? <Link to={`${agentSessionsPath(space, v.agent_id, p.session_id)}?run=${run}`}>查看本轮 Run · {run}</Link> : <span className="muted">未受理</span>}</div>
    })}</div>}
    <p className="muted">耗时为首轮受理到最后一轮进入收尾的时间跨度；— 表示指标暂不可用。</p>
  </section>
}
function completedTurns(p: Progress | undefined, latestSucceeded: boolean) {
  if (!p) return 0
  const n = p.run_ids.length
  if (p.status === 'succeeded' || p.failure_stage === 'submit_run' || latestSucceeded) return n
  return Math.max(0, n - 1)
}
