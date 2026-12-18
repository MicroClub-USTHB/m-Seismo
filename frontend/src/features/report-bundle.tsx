import { useMutation } from '@tanstack/react-query'
import { Download } from 'lucide-react'
import { api } from '../lib/api'
import { saveBlob } from '../lib/download'
import { McButton } from '../components/mc-button'

/** Downloads a report's debug bundle: one zip with the report JSON and its
 * attachments, to share with someone who has no access to m-Seismo. */
export function DownloadBundleButton({ appId, reportId, size }: { appId: string; reportId: string; size?: 'sm' }) {
  const download = useMutation({
    mutationFn: async () => {
      const file = await api.download(`/apps/${appId}/reports/${reportId}/bundle`)
      saveBlob(file.blob, file.filename ?? `report-${reportId}.zip`)
    },
  })

  return (
    <span className="inline-flex items-center gap-2">
      <McButton
        variant="secondary"
        size={size}
        icon="leading"
        iconDefinition={<Download />}
        onClick={() => download.mutate()}
        isLoading={download.isPending}
        aria-busy={download.isPending}
      >
        Download bundle
      </McButton>
      {download.isError && (
        <span role="alert" className="text-xs text-destructive">
          {download.error.message}
        </span>
      )}
    </span>
  )
}
