import { useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { FormDialog } from '../../components/FormDialog'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { WorkspaceListTable, WorkspaceListToolbar } from '../../components/WorkspaceList'
import { list, request, type Schema } from '../../lib/api'

type Space = Schema['Space']
type Member = Schema['Member']
type Model = Schema['Model']

const memberColumns = ['用户名', '角色', '操作']
const ownerModelColumns = ['名称', '模型 ID', 'Base URL', '上下文 / 输出', '温度', '编辑', '停用']
const memberModelColumns = ['名称', '模型 ID', 'Base URL', '上下文 / 输出', '温度']

async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      return false
    }
  }
  const textarea = document.createElement('textarea')
  textarea.value = text
  textarea.style.position = 'fixed'
  textarea.style.opacity = '0'
  document.body.appendChild(textarea)
  textarea.select()
  try {
    return document.execCommand('copy')
  } finally {
    document.body.removeChild(textarea)
  }
}

export function Members({ space, user, onLeave }: { space: Space; user: Schema['User']; onLeave: () => void }) {
  const client = useQueryClient()
  const { showSnackbar } = useSnackbar()
  const base = `/spaces/${space.id}`
  const [adding, setAdding] = useState(false)
  const [removing, setRemoving] = useState<Member | null>(null)

  const members = useQuery({
    queryKey: ['private', space.id, 'members'],
    queryFn: ({ signal }) => list<Member>(`${base}/members`, signal),
    refetchInterval: q => q.state.error ? false : 5000,
  })

  const sorted = useMemo(
    () => [...(members.data ?? [])].sort((a, b) => Number(b.is_owner) - Number(a.is_owner) || a.username.localeCompare(b.username)),
    [members.data],
  )

  const refresh = () => {
    void client.invalidateQueries({ queryKey: ['private', space.id] })
    void client.invalidateQueries({ queryKey: ['spaces'] })
  }

  return (
    <section aria-label="空间成员">
      <WorkspaceListToolbar space={space} name="空间成员">
        {space.is_owner && (
          <button type="button" onClick={() => setAdding(true)}>
            <Icon name="plus" />添加成员
          </button>
        )}
      </WorkspaceListToolbar>

      {members.error && <p role="alert">{members.error.message}</p>}
      {members.isPending && <p role="status">正在读取成员列表…</p>}
      {members.data?.length === 0 && <p className="muted">当前空间还没有成员。</p>}

      {!!sorted.length && (
        <WorkspaceListTable
          label="成员列表"
          columns={memberColumns}
          className="member-table"
          columnGroup={
            <colgroup>
              <col />
              <col className="member-role-column" />
              <col className="agent-action-column" />
            </colgroup>
          }
        >
          {sorted.map(member => {
            const isSelf = user.id === member.id
            const canAct = !member.is_owner && (space.is_owner || isSelf)
            return (
              <tr key={member.id}>
                <td>
                  <div className="member-name-cell">
                    <Icon name="user" size={16} className="member-avatar-icon" />
                    <span className="workspace-list-name">{member.username}</span>
                    {isSelf && <span className="openapi-status">当前账号</span>}
                  </div>
                </td>
                <td>
                  <span className={member.is_owner ? 'openapi-status openapi-status-active' : 'openapi-status'}>
                    {member.is_owner ? '管理员' : '成员'}
                  </span>
                </td>
                <td>
                  {canAct ? (
                    <button
                      type="button"
                      className="icon-button agent-action openapi-revoke-action"
                      aria-label={isSelf ? '退出空间' : `移除 ${member.username}`}
                      title={isSelf ? '退出空间' : `移除 ${member.username}`}
                      onClick={() => setRemoving(member)}
                    >
                      <Icon name={isSelf ? 'logout' : 'trash'} size={17} />
                    </button>
                  ) : (
                    <span className="muted">—</span>
                  )}
                </td>
              </tr>
            )
          })}
        </WorkspaceListTable>
      )}

      {adding && (
        <AddMemberDialog
          base={base}
          onClose={() => setAdding(false)}
          onAdded={addedName => {
            setAdding(false)
            showSnackbar({ title: `已添加成员「${addedName}」`, icon: 'check' })
            refresh()
          }}
        />
      )}

      {removing && (
        <RemoveMemberDialog
          base={base}
          member={removing}
          isSelf={removing.id === user.id}
          onClose={() => setRemoving(null)}
          onRemoved={removed => {
            setRemoving(null)
            if (removed.id === user.id) {
              showSnackbar({ title: '已退出空间', detail: space.name, icon: 'logout' })
              client.removeQueries({ queryKey: ['private', space.id] })
              onLeave()
            } else {
              showSnackbar({ title: `已移除成员「${removed.username}」`, icon: 'trash' })
            }
            refresh()
          }}
        />
      )}
    </section>
  )
}

function AddMemberDialog({ base, onClose, onAdded }: {
  base: string
  onClose: () => void
  onAdded: (username: string) => void
}) {
  const [username, setUsername] = useState('')
  const add = useMutation({
    mutationFn: () => request(`${base}/members`, 'POST', { username: username.trim() }),
    onSuccess: () => onAdded(username.trim()),
  })

  return (
    <FormDialog title="添加成员" pending={add.isPending} close={onClose}>
      {dismiss => (
        <form className="openapi-form" onSubmit={event => { event.preventDefault(); if (!add.isPending && username.trim()) add.mutate() }}>
          <p className="muted" style={{ margin: 0 }}>邀请已有账号加入当前空间，成员可查看空间内的 Agent、Skill 与可用模型。</p>
          <label>
            已有账号用户名
            <input
              value={username}
              onChange={event => { setUsername(event.target.value); if (add.isError) add.reset() }}
              placeholder="输入用户名"
              maxLength={100}
              required
              autoFocus
              disabled={add.isPending}
            />
          </label>
          {add.error && <p role="alert">{add.error.message}</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" disabled={add.isPending} onClick={dismiss}>
              <Icon name="close" />取消
            </button>
            <button type="submit" disabled={add.isPending || !username.trim()}>
              <Icon name={add.isPending ? 'loader' : 'plus'} className={add.isPending ? 'icon-spin' : undefined} />
              {add.isPending ? '正在添加…' : '添加成员'}
            </button>
          </div>
        </form>
      )}
    </FormDialog>
  )
}

function RemoveMemberDialog({ base, member, isSelf, onClose, onRemoved }: {
  base: string
  member: Member
  isSelf: boolean
  onClose: () => void
  onRemoved: (member: Member) => void
}) {
  const remove = useMutation({
    mutationFn: () => request(`${base}/members/${member.id}`, 'DELETE'),
    onSuccess: () => onRemoved(member),
  })

  return (
    <FormDialog title={isSelf ? '退出空间' : `移除成员「${member.username}」`} pending={remove.isPending} close={onClose}>
      {dismiss => (
        <div className="openapi-form">
          <p className="muted" style={{ margin: 0 }}>
            {isSelf
              ? '退出后将立即失去当前空间的访问权限，如需再次进入需由管理员重新邀请。'
              : `移除后，${member.username} 将立即失去当前空间的访问权限，正在进行的实时连接也会中断。`}
          </p>
          {remove.error && <p role="alert">{remove.error.message}</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" disabled={remove.isPending} onClick={dismiss}>取消</button>
            <button type="button" className="danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
              {remove.isPending ? (isSelf ? '正在退出…' : '正在移除…') : (isSelf ? '确认退出' : '确认移除')}
            </button>
          </div>
        </div>
      )}
    </FormDialog>
  )
}

export function Models({ space }: { space: Space }) {
  const client = useQueryClient()
  const { showSnackbar } = useSnackbar()
  const base = `/spaces/${space.id}`
  const [creating, setCreating] = useState(false)
  const [editing, setEditing] = useState<Model | null>(null)
  const [disabling, setDisabling] = useState<Model | null>(null)
  const [copiedId, setCopiedId] = useState<string | null>(null)
  const copyTimer = useRef<number | null>(null)

  useEffect(() => () => {
    if (copyTimer.current !== null) window.clearTimeout(copyTimer.current)
  }, [])

  const copyModelId = async (rowId: string, modelId: string) => {
    const ok = await copyText(modelId)
    if (!ok) {
      showSnackbar({ title: '复制失败', detail: '请手动复制模型 ID', icon: 'alert', role: 'alert' })
      return
    }
    setCopiedId(rowId)
    showSnackbar({ title: '已复制模型 ID', detail: modelId, icon: 'copy' })
    if (copyTimer.current !== null) window.clearTimeout(copyTimer.current)
    copyTimer.current = window.setTimeout(() => {
      setCopiedId(current => current === rowId ? null : current)
    }, 2000)
  }

  const query = useQuery({
    queryKey: ['private', space.id, 'models'],
    queryFn: ({ signal }) => list<Model>(`${base}/models${space.is_owner ? '' : '?available=true'}`, signal),
  })
  const capabilities = useQuery({
    queryKey: ['private', space.id, 'capabilities'],
    queryFn: ({ signal }) => request<Schema['ModelCapabilities']>(`${base}/model-capabilities`, 'GET', undefined, signal),
  })

  const refresh = () => {
    void client.invalidateQueries({ queryKey: ['private', space.id, 'models'] })
  }

  const columns = space.is_owner ? ownerModelColumns : memberModelColumns

  return (
    <section aria-label="模型配置">
      <WorkspaceListToolbar space={space} name="模型配置">
        {space.is_owner && (
          <button type="button" disabled={!capabilities.data} onClick={() => setCreating(true)}>
            <Icon name="plus" />创建模型
          </button>
        )}
      </WorkspaceListToolbar>

      {[query.error, capabilities.error].filter(Boolean).map((err, i) => (
        <p role="alert" key={i}>{err?.message}</p>
      ))}
      {query.isPending && <p role="status">正在读取模型配置…</p>}
      {query.data?.length === 0 && (
        <p className="muted">
          {space.is_owner ? '尚无模型配置，点击右上角创建第一个模型。' : '当前空间尚无可用模型配置。'}
        </p>
      )}

      {!!query.data?.length && (
        <WorkspaceListTable
          label={space.is_owner ? '模型列表' : '可用模型'}
          columns={columns}
          className={space.is_owner ? 'model-table' : 'model-table model-table--readonly'}
          columnGroup={
            <colgroup>
              <col className="model-name-column" />
              <col className="model-id-column" />
              <col />
              <col className="model-capacity-column" />
              <col className="model-temp-column" />
              {space.is_owner && <col className="agent-action-column" span={2} />}
            </colgroup>
          }
        >
          {query.data.map(model => (
            <tr key={model.id}>
              <td>
                <div className="openapi-name-cell">
                  {space.is_owner ? (
                    <button
                      type="button"
                      className="workspace-list-name model-name-button"
                      onClick={() => setEditing(model)}
                    >
                      {model.name}
                    </button>
                  ) : (
                    <span className="workspace-list-name">{model.name}</span>
                  )}
                  <span className={`openapi-status ${model.enabled ? 'openapi-status-active' : 'openapi-status-revoked'}`}>
                    {model.enabled ? '已启用' : '已停用'}
                  </span>
                  <span className="openapi-status" title={model.provider}>
                    {modelProviderLabel(model.provider)}
                  </span>
                </div>
              </td>
              <td>
                <div className="agent-id-cell">
                  <code className="agent-id-value" title={model.model_id}>{model.model_id}</code>
                  <button
                    type="button"
                    className="icon-button openapi-copy-icon"
                    aria-label={`复制 ${model.name} 的模型 ID`}
                    title={copiedId === model.id ? '已复制' : '复制模型 ID'}
                    onClick={() => { void copyModelId(model.id, model.model_id) }}
                  >
                    <Icon name={copiedId === model.id ? 'check' : 'copy'} size={15} />
                  </button>
                </div>
              </td>
              <td>
                <code className="model-url-value" title={model.base_url}>{model.base_url}</code>
              </td>
              <td>
                <span className="model-number">{model.context_window.toLocaleString()} / {model.max_output_tokens.toLocaleString()}</span>
              </td>
              <td>
                <span className="model-number">{model.temperature}</span>
              </td>
              {space.is_owner && (
                <>
                  <td>
                    <button
                      type="button"
                      className="icon-button agent-action"
                      aria-label={`编辑 ${model.name}`}
                      title="编辑"
                      onClick={() => setEditing(model)}
                    >
                      <Icon name="edit" size={17} />
                    </button>
                  </td>
                  <td>
                    {model.enabled ? (
                      <button
                        type="button"
                        className="icon-button agent-action openapi-revoke-action"
                        aria-label={`停用 ${model.name}`}
                        title="停用"
                        onClick={() => setDisabling(model)}
                      >
                        <Icon name="ban" size={18} />
                      </button>
                    ) : (
                      <span className="muted">—</span>
                    )}
                  </td>
                </>
              )}
            </tr>
          ))}
        </WorkspaceListTable>
      )}

      {creating && capabilities.data && (
        <ModelFormDialog
          base={base}
          editing={null}
          capabilities={capabilities.data}
          onClose={() => setCreating(false)}
          onSaved={savedName => {
            setCreating(false)
            showSnackbar({ title: `已创建模型「${savedName}」`, icon: 'check' })
            refresh()
          }}
        />
      )}

      {editing && capabilities.data && (
        <ModelFormDialog
          key={`${editing.id}-${editing.revision}`}
          base={base}
          editing={editing}
          capabilities={capabilities.data}
          onClose={() => setEditing(null)}
          onSaved={savedName => {
            setEditing(null)
            showSnackbar({ title: `已保存模型「${savedName}」`, icon: 'check' })
            refresh()
          }}
        />
      )}

      {disabling && (
        <DisableModelDialog
          base={base}
          model={disabling}
          onClose={() => setDisabling(null)}
          onDisabled={() => {
            const targetName = disabling.name
            setDisabling(null)
            showSnackbar({ title: `已停用模型「${targetName}」`, icon: 'ban' })
            refresh()
          }}
        />
      )}
    </section>
  )
}

type ModelProvider = Schema['Model']['provider']

const ALL_MODEL_PROVIDERS: ModelProvider[] = ['openai', 'openai-responses', 'ark']

const MODEL_PROVIDER_META: Record<ModelProvider, {
  label: string
  shortLabel: string
  defaultBaseURL: string
  urlPlaceholder: string
  modelPlaceholder: string
}> = {
  openai: {
    label: 'OpenAI Chat Completions',
    shortLabel: 'Chat Completions',
    defaultBaseURL: 'https://api.openai.com/v1',
    urlPlaceholder: 'https://api.openai.com/v1',
    modelPlaceholder: '例如 gpt-4.1 / deepseek-chat / 推理接入点 ID',
  },
  'openai-responses': {
    label: 'OpenAI Responses API',
    shortLabel: 'Responses API',
    defaultBaseURL: 'https://api.openai.com/v1',
    urlPlaceholder: 'https://api.openai.com/v1',
    modelPlaceholder: '例如 gpt-5 / o3 / gpt-4.1',
  },
  ark: {
    label: '火山方舟 (Ark)',
    shortLabel: 'Ark',
    defaultBaseURL: 'https://ark.cn-beijing.volces.com/api/v3',
    urlPlaceholder: 'https://…/api/v3',
    modelPlaceholder: '已开通的模型或推理接入点 ID',
  },
}

function modelProviderLabel(provider: ModelProvider): string {
  return MODEL_PROVIDER_META[provider]?.shortLabel ?? provider
}

function ModelFormDialog({ base, editing, capabilities, onClose, onSaved }: {
  base: string
  editing: Model | null
  capabilities: Schema['ModelCapabilities']
  onClose: () => void
  onSaved: (name: string) => void
}) {
  const providers: ModelProvider[] = capabilities.providers?.length ? capabilities.providers : ALL_MODEL_PROVIDERS
  const initialProvider: ModelProvider = editing?.provider ?? capabilities.provider
  const [provider, setProvider] = useState<ModelProvider>(initialProvider)
  const [name, setName] = useState(editing?.name ?? '')
  const [modelID, setModelID] = useState(editing?.model_id ?? '')
  const [baseURL, setBaseURL] = useState(editing?.base_url ?? MODEL_PROVIDER_META[initialProvider].defaultBaseURL)
  const [apiKey, setAPIKey] = useState('')
  const [context, setContext] = useState(editing?.context_window ?? 32768)
  const [output, setOutput] = useState(editing?.max_output_tokens ?? 4096)
  const [temperature, setTemperature] = useState(editing?.temperature ?? 0.7)
  const [enabled, setEnabled] = useState(editing?.enabled ?? true)

  const providerMeta = MODEL_PROVIDER_META[provider] ?? MODEL_PROVIDER_META.openai

  const handleProviderChange = (next: ModelProvider) => {
    const prevDefault = MODEL_PROVIDER_META[provider]?.defaultBaseURL
    setProvider(next)
    if (!editing && (!baseURL.trim() || baseURL === prevDefault)) {
      setBaseURL(MODEL_PROVIDER_META[next].defaultBaseURL)
    }
  }

  const save = useMutation({
    mutationFn: () => request(
      `${base}/models${editing ? `/${editing.id}` : ''}`,
      editing ? 'PUT' : 'POST',
      {
        name,
        model_id: modelID,
        base_url: baseURL,
        api_key: apiKey,
        provider,
        context_window: context,
        max_output_tokens: output,
        temperature,
        enabled,
        ...(editing ? { revision: editing.revision } : {}),
      } satisfies Schema['ModelInput'],
    ),
    onSuccess: () => {
      setAPIKey('')
      onSaved(name.trim() || modelID)
    },
  })

  return (
    <FormDialog
      title={editing ? `编辑 ${editing.name}` : '创建模型'}
      pending={save.isPending}
      close={onClose}
      className="model-form-dialog"
    >
      {dismiss => (
        <form className="form-grid model-dialog-form" onSubmit={event => { event.preventDefault(); if (!save.isPending) save.mutate() }}>
          <p className="muted full-width" style={{ margin: 0 }}>
            {providerMeta.label} · 文本输入 · 工具调用 · 流式输出。API Key 加密保存，保存后不会再次显示。
          </p>
          <label className="full-width">
            模型协议
            <select
              value={provider}
              onChange={e => handleProviderChange(e.target.value as ModelProvider)}
              disabled={save.isPending}
            >
              {providers.map(p => (
                <option key={p} value={p}>
                  {MODEL_PROVIDER_META[p]?.label ?? p}
                </option>
              ))}
            </select>
          </label>
          <label>
            模型名称
            <input value={name} onChange={e => setName(e.target.value)} required maxLength={100} autoFocus disabled={save.isPending} />
          </label>
          <label>
            模型 ID
            <input value={modelID} onChange={e => setModelID(e.target.value)} required maxLength={128} placeholder={providerMeta.modelPlaceholder} disabled={save.isPending} />
          </label>
          <label className="full-width">
            Base URL
            <input type="url" value={baseURL} onChange={e => setBaseURL(e.target.value)} required maxLength={2048} placeholder={providerMeta.urlPlaceholder} disabled={save.isPending} />
          </label>
          <label className="full-width">
            {editing ? 'API Key（留空保留）' : 'API Key'}
            <input type="password" autoComplete="new-password" value={apiKey} onChange={e => setAPIKey(e.target.value)} required={!editing} maxLength={8192} disabled={save.isPending} />
          </label>
          <label>
            上下文容量
            <input type="number" min={2} max={2000000} value={context} onChange={e => setContext(Number(e.target.value))} required disabled={save.isPending} />
          </label>
          <label>
            最大输出 Token
            <input type="number" min={1} max={Math.max(1, context - 1)} value={output} onChange={e => setOutput(Number(e.target.value))} required disabled={save.isPending} />
          </label>
          <label>
            温度
            <input type="number" min={0} max={2} step={0.1} value={temperature} onChange={e => setTemperature(Number(e.target.value))} required disabled={save.isPending} />
          </label>
          <label className="checkbox model-enabled-toggle">
            <input type="checkbox" checked={enabled} onChange={e => setEnabled(e.target.checked)} disabled={save.isPending} />
            启用模型
          </label>
          {save.error && <p role="alert" className="full-width">{save.error.message}</p>}
          <div className="dialog-actions full-width">
            <button type="button" className="secondary" disabled={save.isPending} onClick={dismiss}>
              <Icon name="close" />取消
            </button>
            <button type="submit" disabled={save.isPending}>
              <Icon name={save.isPending ? 'loader' : (editing ? 'check' : 'plus')} className={save.isPending ? 'icon-spin' : undefined} />
              {save.isPending ? '正在保存…' : (editing ? '保存模型' : '创建模型')}
            </button>
          </div>
        </form>
      )}
    </FormDialog>
  )
}

function DisableModelDialog({ base, model, onClose, onDisabled }: {
  base: string
  model: Model
  onClose: () => void
  onDisabled: () => void
}) {
  const disable = useMutation({
    mutationFn: () => request(`${base}/models/${model.id}`, 'DELETE', { revision: model.revision }),
    onSuccess: onDisabled,
  })

  return (
    <FormDialog title={`停用「${model.name}」`} pending={disable.isPending} close={onClose}>
      {dismiss => (
        <div className="openapi-form">
          <p className="muted" style={{ margin: 0 }}>
            停用后该模型将不再可供新会话或 Agent 选择，已有历史记录不受影响；后续可随时通过编辑重新启用。
          </p>
          {disable.error && <p role="alert">{disable.error.message}</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" disabled={disable.isPending} onClick={dismiss}>取消</button>
            <button type="button" className="danger" disabled={disable.isPending} onClick={() => disable.mutate()}>
              {disable.isPending ? '正在停用…' : '确认停用'}
            </button>
          </div>
        </div>
      )}
    </FormDialog>
  )
}
