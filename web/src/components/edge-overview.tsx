import { useEffect, useState } from "react"
import { useI18n } from "@/i18n"
import { api, type EdgeReport } from "@/lib/api"
import { formatBytes } from "./tag-detail-dialog"

function size(n: number) {
  return formatBytes(n).replace(/([KMGT])B$/, "$1iB")
}

export function EdgeOverview({ refresh }: { refresh: number }) {
  const { t, locale, formatDate } = useI18n()
  const [data, setData] = useState<{ sites: EdgeReport[]; time: Date }>()
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    const controller = new AbortController()
    let timer: number
    async function update() {
      try {
        const sites = await api.edges(AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]))
        if (controller.signal.aborted) return
        setData({ sites, time: new Date() })
        setFailed(false)
      } catch {
        if (!controller.signal.aborted) setFailed(true)
      } finally {
        if (!controller.signal.aborted) timer = window.setTimeout(update, 30000)
      }
    }
    void update()
    return () => {
      controller.abort()
      window.clearTimeout(timer)
    }
  }, [refresh])

  return (
    <>
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="text-base font-semibold">{t("edgeTitle")}</h2>
        <span className="text-xs text-muted-foreground">
          {data ? t("edgeUpdated", { time: data.time.toLocaleTimeString(locale) }) : !failed && t("loading")}
        </span>
      </div>
      {failed && <p role="alert" className="text-sm text-destructive">{t("edgeError")}</p>}
      {!failed && data?.sites.length === 0 && (
        <p className="text-sm text-muted-foreground">{t("edgeEmpty")}</p>
      )}
      {data?.sites.map(({ host, stats }) => {
        const total = stats ? stats.hits + stats.misses : 0
        const percent = stats ? (100 * stats.diskUsed) / stats.diskTotal : 0
        return (
          <section key={host} className="rounded-lg border p-4">
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
              <h3 className="font-mono text-sm font-semibold">{host}</h3>
              <span className={stats && !failed ? "text-emerald-600" : "text-destructive"}>
                {stats && !failed ? t("online") : t("edgeUnknown")}
              </span>
              {stats && <span className="text-muted-foreground sm:ml-auto">{t("edgeSince", { date: formatDate(stats.since) })}</span>}
            </div>
            {stats && (
              <dl className="mt-5 grid grid-cols-2 gap-5 text-xs text-muted-foreground lg:grid-cols-4">
                <div>
                  <dt>{t("edgeRate")}</dt>
                  <dd className="my-1 text-xl font-medium text-foreground tabular-nums">{total ? `${(100 * stats.hits / total).toFixed(1)}%` : "—"}</dd>
                  <dd>{t("edgeCounts", { hits: stats.hits, total })}</dd>
                </div>
                <div>
                  <dt>{t("edgeOrigin")}</dt>
                  <dd className="my-1 text-xl font-medium text-foreground tabular-nums">{size(stats.originBytes)}</dd>
                  <dd>{stats.bytesPerSecond ? t("edgeLimit", { rate: size(stats.bytesPerSecond) }) : t("edgeUnlimited")}</dd>
                </div>
                <div>
                  <dt>{t("edgeSaved")}</dt>
                  <dd className="my-1 text-xl font-medium text-foreground tabular-nums">{size(stats.savedBytes)}</dd>
                </div>
                <div>
                  <dt>{t("edgeDisk")}</dt>
                  <dd className="my-1 text-xl font-medium text-foreground tabular-nums">{percent.toFixed(1)}%</dd>
                  <dd>{size(stats.diskUsed)} / {size(stats.diskTotal)}</dd>
                  <dd><progress aria-label={t("edgeDisk")} className="mt-2 h-1 w-full accent-emerald-600" max={100} value={percent} /></dd>
                </div>
              </dl>
            )}
          </section>
        )
      })}
      <p className="text-xs text-muted-foreground">{t("edgeNote")}</p>
    </>
  )
}
