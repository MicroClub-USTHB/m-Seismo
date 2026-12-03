import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, type DeleteInstallationResult, type ReportStatus } from '../lib/api'
import { McBadge } from '../components/mc-badge'
import { McButton } from '../components/mc-button'
import { McInput } from '../components/mc-input'
import {
  McDialog,
  McDialogContent,
  McDialogDescription,
  McDialogFooter,
  McDialogHeader,
  McDialogTitle,
  McDialogTrigger,
} from '../components/mc-dialog'

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export function StatusBadge({ status }: { status: ReportStatus }) {
  switch (status) {
    case 'delivered':
      return (
        <McBadge variant="outline" className="text-success">
          Delivered
        </McBadge>
      )
    case 'queued':
      return <McBadge variant="secondary">Queued</McBadge>
    default:
      return <McBadge variant="destructive">Failed</McBadge>
  }
}

export function formatDate(iso: string | undefined) {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

/** Re-queues a report so the worker tries to deliver it again. */
export function RetryButton({ appId, reportId, size }: { appId: string; reportId: string; size?: 'sm' }) {
  const queryClient = useQueryClient()
  const retry = useMutation({
    mutationFn: () => api.post(`/apps/${appId}/reports/${reportId}/retry`),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ['apps', appId, 'reports'] }),
  })

  return (
    <span className="inline-flex items-center gap-2">
      <McButton variant="secondary" size={size} onClick={() => retry.mutate()} isLoading={retry.isPending}>
        Retry
      </McButton>
      {retry.isSuccess && <span className="text-xs text-muted-foreground">Queued</span>}
      {retry.isError && <span className="text-xs text-destructive">{retry.error.message}</span>}
    </span>
  )
}

/** A destructive action behind a confirmation dialog. `onConfirm` resolves
 * to close the dialog; a rejection keeps it open with the error shown. */
function ConfirmDelete({
  trigger,
  title,
  description,
  confirmLabel,
  onConfirm,
  isPending,
  error,
  onOpenChange,
  children,
  canConfirm = true,
}: {
  trigger: React.ReactElement
  title: string
  description: React.ReactNode
  confirmLabel: string
  onConfirm: () => Promise<unknown>
  isPending: boolean
  error: Error | null
  onOpenChange?: (open: boolean) => void
  children?: React.ReactNode
  canConfirm?: boolean
}) {
  const [open, setOpen] = useState(false)

  function change(next: boolean) {
    setOpen(next)
    onOpenChange?.(next)
  }

  return (
    <McDialog open={open} onOpenChange={change}>
      <McDialogTrigger render={trigger} />
      <McDialogContent className="sm:min-h-0">
        <McDialogHeader>
          <McDialogTitle>{title}</McDialogTitle>
          <McDialogDescription>{description}</McDialogDescription>
        </McDialogHeader>
        {children}
        {error && <p className="text-sm text-destructive">{error.message}</p>}
        <McDialogFooter>
          <McButton variant="secondary" onClick={() => change(false)} disabled={isPending}>
            Cancel
          </McButton>
          <McButton
            destructive
            isLoading={isPending}
            disabled={!canConfirm}
            onClick={() =>
              onConfirm().then(
                () => change(false),
                () => {
                  /* shown through `error` */
                },
              )
            }
          >
            {confirmLabel}
          </McButton>
        </McDialogFooter>
      </McDialogContent>
    </McDialog>
  )
}

/** Deletes one report and its attachments after a confirmation. */
export function DeleteReportButton({
  appId,
  reportId,
  size,
  onDeleted,
}: {
  appId: string
  reportId: string
  size?: 'sm'
  onDeleted?: () => void
}) {
  const queryClient = useQueryClient()
  const remove = useMutation({
    mutationFn: () => api.delete(`/apps/${appId}/reports/${reportId}`),
    onSuccess: () => {
      onDeleted?.()
      // The deleted report's own page would only refetch into a 404.
      queryClient.removeQueries({ queryKey: ['apps', appId, 'reports', 'detail', reportId] })
      queryClient.invalidateQueries({
        queryKey: ['apps', appId, 'reports'],
        predicate: (q) => q.queryKey[3] !== 'detail',
      })
    },
  })

  return (
    <ConfirmDelete
      trigger={
        <McButton variant="tertiary" destructive size={size}>
          Delete
        </McButton>
      }
      title="Delete this report?"
      description="The report and its attachments are deleted for good. Issues already opened on your tracker are left as they are."
      confirmLabel="Delete report"
      onConfirm={() => remove.mutateAsync()}
      isPending={remove.isPending}
      error={remove.error}
      onOpenChange={(open) => !open && remove.reset()}
    />
  )
}

/** Deletes every report and attachment sent by one installation after a
 * confirmation. Without `installationId` the admin types it in. */
export function DeleteInstallationButton({
  appId,
  installationId,
  onDeleted,
}: {
  appId: string
  installationId?: string
  onDeleted?: (deleted: number) => void
}) {
  const queryClient = useQueryClient()
  const [typed, setTyped] = useState('')
  const [done, setDone] = useState<number | null>(null)
  const target = (installationId ?? typed).trim()
  const valid = UUID_RE.test(target)

  const remove = useMutation({
    mutationFn: () => api.delete<DeleteInstallationResult>(`/apps/${appId}/installations/${target}/reports`),
    onSuccess: (res) => {
      setDone(res.deleted)
      onDeleted?.(res.deleted)
      queryClient.removeQueries({ queryKey: ['apps', appId, 'reports', 'detail'] })
      queryClient.invalidateQueries({ queryKey: ['apps', appId, 'reports'] })
    },
  })

  return (
    <span className="inline-flex items-center gap-2">
      <ConfirmDelete
        trigger={
          <McButton variant="secondary" destructive>
            {installationId ? 'Delete all from this installation' : 'Delete by installation'}
          </McButton>
        }
        title="Delete every report of an installation?"
        description={
          installationId ? (
            <>
              Every report and attachment sent by installation <code className="break-all">{installationId}</code> is
              deleted for good. Issues already opened on your tracker are left as they are.
            </>
          ) : (
            'Every report and attachment sent by this installation is deleted for good. Issues already opened on your tracker are left as they are.'
          )
        }
        confirmLabel="Delete reports"
        canConfirm={valid}
        onConfirm={() => remove.mutateAsync()}
        isPending={remove.isPending}
        error={remove.error}
        onOpenChange={(open) => {
          if (open) setDone(null)
          if (!open) {
            remove.reset()
            setTyped('')
          }
        }}
      >
        {!installationId && (
          <McInput
            label="Installation ID"
            autoFocus
            placeholder="00000000-0000-0000-0000-000000000000"
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
            error={typed.trim() !== '' && !valid ? 'Not a valid installation ID' : undefined}
          />
        )}
      </ConfirmDelete>
      {done !== null && (
        <span className="text-xs text-muted-foreground">
          {done === 1 ? '1 report deleted' : `${done} reports deleted`}
        </span>
      )}
    </span>
  )
}
