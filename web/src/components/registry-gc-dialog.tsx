import { useEffect, useState } from "react"
import { formatBytes } from "@/components/tag-detail-dialog"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { useI18n } from "@/i18n"
import { api, ApiRequestError, type RegistryGCJob } from "@/lib/api"

export function RegistryGCDialog({ onClose }: { onClose: () => void }) {
  const { t, formatDate } = useI18n()
  const [jobs, setJobs] = useState<RegistryGCJob[]>()
  const [failure, setFailure] = useState<number>()
  const [revision, setRevision] = useState(0)
  const [pending, setPending] = useState(false)
  const [backup, setBackup] = useState(false)
  const [confirmation, setConfirmation] = useState("")
  const latest = jobs?.[0]
  const active = latest && !latest.finished
  const [expired, setExpired] = useState(false)
  const canExecute = latest?.preview && latest.phase === "done" && latest.blobs > 0 && !expired

  useEffect(() => {
    setExpired(false)
    if (!latest?.preview || !latest.finished || latest.phase !== "done" || !latest.blobs) return
    const remaining = Date.parse(latest.finished) + 15 * 60_000 - Date.now()
    const timer = window.setTimeout(() => setExpired(true), Math.max(0, remaining))
    return () => window.clearTimeout(timer)
  }, [latest])

  useEffect(() => {
    if (pending) return
    const controller = new AbortController()
    let timer: number | undefined
    async function load() {
      try {
        const list = await api.registryGCHistory(controller.signal)
        if (controller.signal.aborted) return
        setJobs(list)
        if (list[0] && !list[0].finished) timer = window.setTimeout(load, 3000)
      } catch (e) {
        if (!controller.signal.aborted) setFailure(e instanceof ApiRequestError ? e.status : 500)
      }
    }
    void load()
    return () => { controller.abort(); window.clearTimeout(timer) }
  }, [pending, revision])

  async function start(previewId?: string) {
    setPending(true)
    setFailure(undefined)
    try {
      const job = previewId
        ? await api.executeRegistryGC(previewId, confirmation, backup)
        : await api.previewRegistryGC()
      setJobs([job, ...(jobs ?? [])].slice(0, 20))
    } catch (e) {
      setFailure(e instanceof ApiRequestError ? e.status : 500)
    } finally {
      setBackup(false)
      setConfirmation("")
      setPending(false)
    }
  }
  function refresh() {
    setBackup(false)
    setConfirmation("")
    setFailure(undefined)
    setJobs(undefined)
    setRevision(v => v + 1)
  }

  return <Dialog open onOpenChange={open => { if (!open) onClose() }}>
    <DialogContent className="sm:max-w-xl">
      <DialogHeader>
        <DialogTitle>{t("storageGC")}</DialogTitle>
        <DialogDescription>{t("storageIntro")}</DialogDescription>
      </DialogHeader>
      {failure && <p role="alert" className="text-sm text-destructive">
        {t(failure === 404 ? "storageDisabled" : failure === 409 ? "storageConflict" : "storageError")}
      </p>}
      {!jobs && !failure && <p role="status">{t("loading")}</p>}
      {latest && <section aria-live="polite" className="grid gap-2 text-sm">
        <div className="flex items-center justify-between gap-3">
          <strong>{t(latest.preview ? "storagePreview" : "storageRun")} · {t(`storage_${latest.phase}`)}</strong>
          <span className="text-xs text-muted-foreground">{formatDate(latest.started)}</span>
        </div>
        {(latest.blobs > 0 || latest.phase === "done") && <div className="rounded-lg bg-muted/50 p-3 tabular-nums">
          {(latest.preview || latest.phase !== "done") && t("storageEstimate", { count: latest.blobs, size: formatBytes(latest.bytes) })}
          {!latest.preview && <p>{t("storageDeleted", { count: latest.deleted })}</p>}
          {latest.phase === "deleting" && <progress className="mt-2 w-full" value={latest.deleted} max={latest.blobs} />}
        </div>}
        {expired && <p>{t("storageExpired")}</p>}
        {latest.phase === "failed" && <p className="text-destructive">{t(`storage_${latest.events.at(-2) ?? "error"}`)}</p>}
        {active && <p>{t(latest.preview || latest.phase === "queued" ? "storageBackground" : "storageLocked")}</p>}
      </section>}
      {canExecute && !failure && <div className="grid gap-3 text-sm">
        <p className="text-destructive">{t("storageWarning")}</p>
        <label className="flex items-center gap-2">
          <input type="checkbox" checked={backup} onChange={e => setBackup(e.target.checked)} />
          {t("storageBackup")}
        </label>
        <label className="grid gap-1.5">{t("storageConfirm")}
          <Input autoComplete="off" value={confirmation} onChange={e => setConfirmation(e.target.value)} />
        </label>
      </div>}
      {latest && <section className="grid gap-2">
        <h3 className="text-sm font-medium">{t("storageHistory")}</h3>
        <div className="max-h-48 divide-y overflow-auto border-y text-xs">
          {jobs?.map(job => <details key={job.id} className="py-2">
            <summary className="cursor-pointer">
              {formatDate(job.started)} · {t(job.preview ? "storagePreview" : "storageRun")} · {t(`storage_${job.phase}`)} · {formatBytes(job.bytes)}
            </summary>
            <p className="mt-2 text-muted-foreground">{job.events.map(event => t(`storage_${event}`)).join(" → ")}</p>
            <p className="mt-1 break-all font-mono text-muted-foreground">{job.worker} · {job.id}</p>
          </details>)}
        </div>
      </section>}
      <DialogFooter>
        <Button variant="outline" onClick={onClose}>{t("close")}</Button>
        {failure ? <Button onClick={refresh}>{t("refresh")}</Button> :
          <Button variant={canExecute ? "outline" : "default"} disabled={!jobs || active || pending} onClick={() => void start()}>{t("storagePreview")}</Button>}
        {canExecute && !failure && <Button variant="destructive" disabled={pending || !backup || confirmation !== "GC"}
          onClick={() => void start(latest.id)}>{t("storageRun")}</Button>}
      </DialogFooter>
    </DialogContent>
  </Dialog>
}
