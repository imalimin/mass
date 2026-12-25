import { useEffect, useRef, useState } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { spacePath, workspaceHomePath } from '../../app/routes'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { APIError, request, type Schema } from '../../lib/api'

export function ProfilePage({ user, fallbackSpaceID }: { user: Schema['User']; fallbackSpaceID?: string }) {
  const navigate = useNavigate()
  const [editingEmail, setEditingEmail] = useState(false)
  const editTriggerRef = useRef<HTMLButtonElement>(null)
  const backTarget = fallbackSpaceID ? spacePath(fallbackSpaceID) : workspaceHomePath
  const avatarText = (user.username.trim()[0] ?? 'U').toUpperCase()

  return (
    <section className="profile-page" aria-label="个人信息">
      <header className="workspace-list-toolbar">
        <nav className="breadcrumbs" aria-label="面包屑">
          <Link to={backTarget}>工作台</Link>
          <span aria-hidden="true">/</span>
          <span aria-current="page">个人信息</span>
        </nav>
        <div className="workspace-list-actions">
          <button type="button" className="secondary" onClick={() => navigate(backTarget)}>
            <Icon name="arrowLeft" size={16} />返回
          </button>
        </div>
      </header>

      <div className="profile-card">
        <div className="profile-row">
          <div className="profile-label">头像</div>
          <div className="profile-value-wrap">
            <span className="profile-avatar" aria-hidden="true">{avatarText}</span>
          </div>
        </div>

        <div className="profile-row">
          <div className="profile-label">昵称</div>
          <div className="profile-value-wrap">
            <span className="profile-value">{user.username}</span>
          </div>
        </div>

        <div className="profile-row">
          <div className="profile-label">邮箱</div>
          <div className="profile-value-wrap">
            <span className={user.email ? 'profile-value' : 'profile-value is-empty'}>
              {user.email || '未设置'}
            </span>
            <button
              ref={editTriggerRef}
              type="button"
              className="profile-edit-trigger"
              onClick={() => setEditingEmail(true)}
            >
              <Icon name="edit" size={15} />修改
            </button>
          </div>
        </div>
      </div>

      {editingEmail && (
        <EditEmailDialog
          initialEmail={user.email ?? ''}
          onClose={() => {
            setEditingEmail(false)
            editTriggerRef.current?.focus()
          }}
        />
      )}
    </section>
  )
}

function EditEmailDialog({ initialEmail, onClose }: { initialEmail: string; onClose: () => void }) {
  const client = useQueryClient()
  const { showSnackbar } = useSnackbar()
  const dialog = useRef<HTMLDialogElement>(null)
  const abort = useRef<AbortController | null>(null)
  const [email, setEmail] = useState(initialEmail)

  const close = () => {
    dialog.current?.close()
    onClose()
  }

  useEffect(() => {
    const controller = new AbortController()
    abort.current = controller
    dialog.current?.showModal()
    return () => controller.abort()
  }, [])

  const save = useMutation({
    mutationFn: (nextEmail: string) =>
      request<Schema['User']>('/auth/me/profile', 'PUT', { email: nextEmail }, abort.current?.signal),
    onSuccess: updated => {
      if (abort.current?.signal.aborted) return
      client.setQueryData<Schema['User']>(['me'], updated)
      void client.invalidateQueries({ queryKey: ['me'] })
      showSnackbar({ title: '个人邮箱已更新', icon: 'check' })
      close()
    },
  })

  const trimmed = email.trim()
  const errorMessage = save.error instanceof APIError
    ? save.error.status === 409 && save.error.code === 'email_already_in_use'
      ? '该邮箱已被其他账号占用。'
      : save.error.status === 400
        ? '请输入有效的邮箱地址。'
        : save.error.message
    : save.error?.message

  return (
    <dialog
      className="create-space-dialog"
      ref={dialog}
      aria-labelledby="edit-email-dialog-title"
      onCancel={event => {
        event.preventDefault()
        if (!save.isPending) close()
      }}
      onClick={event => {
        if (event.target === event.currentTarget && !save.isPending) {
          const rect = event.currentTarget.getBoundingClientRect()
          if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) {
            close()
          }
        }
      }}
    >
      <form onSubmit={event => {
        event.preventDefault()
        if (!save.isPending && trimmed) save.mutate(trimmed)
      }}>
        <h2 id="edit-email-dialog-title">修改邮箱</h2>
        <p className="muted">请输入新的个人邮箱地址。</p>
        <label>
          邮箱
          <input
            type="email"
            autoComplete="email"
            placeholder="name@example.com"
            value={email}
            onChange={event => setEmail(event.target.value)}
            maxLength={254}
            required
            disabled={save.isPending}
          />
        </label>
        {errorMessage && <p role="alert">{errorMessage}</p>}
        <div className="dialog-actions">
          <button className="secondary" type="button" disabled={save.isPending} onClick={close}>取消</button>
          <button disabled={save.isPending || !trimmed}>{save.isPending ? '正在保存…' : '保存'}</button>
        </div>
      </form>
    </dialog>
  )
}
