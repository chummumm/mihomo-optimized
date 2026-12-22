import classnames from 'classnames'
import { useAtomValue } from 'jotai'
import { AnimatePresence, motion, useIsPresent } from 'motion/react'
import { useEffect, useMemo, useRef, useState } from 'react'

import { Card, Icon, formatRate, delayStatus, springs, useLineColor } from '@components'
import { INTERNAL_CONNECTIONS, UNKNOWN_CONNECTIONS } from '@containers/Connections/source'
import { useConnections } from '@containers/Connections/store'
import { proxyGroupMapping, proxyMapping, useConnectionStreamReader, useI18n, useProxy } from '@stores'

import { type TopologyLink, TopologyRenderer } from './draw'
import { buildTopology } from './model'
import { resolveProxyExit } from '../../resolve'
import './style.css'

const PREFERENCE = 'ui.topology'

function readOpen () {
    try {
        return localStorage.getItem(PREFERENCE) !== 'hidden'
    } catch {
        return true
    }
}

function writeOpen (open: boolean) {
    try {
        localStorage.setItem(PREFERENCE, open ? 'shown' : 'hidden')
    } catch {
        // storage unavailable; the map simply opens next time
    }
}

// Scrolls to the card or tile a map box stands for and lights it once.
function reveal (target: { type: 'group' | 'node', name: string }) {
    const selector = target.type === 'group' ? '.proxy-group[data-group]' : '.proxy-item[data-node]'
    const attribute = target.type === 'group' ? 'data-group' : 'data-node'
    const element = Array.from(document.querySelectorAll<HTMLElement>(selector)).find(item => item.getAttribute(attribute) === target.name)
    if (element === undefined) return
    const smooth = !window.matchMedia('(prefers-reduced-motion: reduce)').matches
    element.scrollIntoView({ behavior: smooth ? 'smooth' : 'auto', block: 'center' })
    element.classList.remove('is-flash')
    void element.offsetWidth
    element.classList.add('is-flash')
    window.setTimeout(() => element.classList.remove('is-flash'), 1400)
}

// The traffic map card. The live view, and its subscription to the controller's
// connection stream, only exist while the map is open.
export function Topology () {
    const { translation } = useI18n()
    const { t } = translation('Proxies')
    const [open, setOpen] = useState(readOpen)

    function toggle () {
        setOpen(!open)
        writeOpen(!open)
    }

    return (
        <Card className={classnames('topology-card', { 'is-open': open })}>
            <div className="topology-head">
                <h2 className="topology-title">{t('topology.title')}</h2>
                <button type="button" className="topology-toggle" aria-expanded={open} onClick={toggle}>
                    <span>{open ? t('topology.hide') : t('topology.show')}</span>
                    <motion.span className="topology-caret" initial={false} animate={{ rotate: open ? 180 : 0 }} transition={springs.snap}>
                        <Icon type="triangle-down" size={12} />
                    </motion.span>
                </button>
            </div>
            <AnimatePresence initial={false}>
                {open && <motion.div
                    key="live"
                    className="topology-body"
                    initial={{ height: 0, opacity: 0 }}
                    animate={{ height: 'auto', opacity: 1 }}
                    exit={{ height: 0, opacity: 0 }}
                    transition={springs.sheet}>
                    <TopologyLive />
                </motion.div>}
            </AnimatePresence>
        </Card>
    )
}

function TopologyLive () {
    const { translation } = useI18n()
    const { t } = translation('Proxies')
    const { t: tc } = translation('Connections')
    const present = useIsPresent()
    const reader = useConnectionStreamReader(present)
    const { connections, rate } = useConnections(reader)
    const { groups } = useProxy()
    const groupByName = useAtomValue(proxyGroupMapping)
    const proxyMap = useAtomValue(proxyMapping)
    const color = useLineColor()
    const model = useMemo(() => {
        const kindOf = (exit: string): TopologyLink['kind'] => {
            const type = proxyMap.get(exit)?.type
            if (exit === 'DIRECT' || type === 'Direct') return 'direct'
            if (exit === 'REJECT' || exit === 'REJECT-DROP' || type === 'Reject') return 'reject'
            return 'proxy'
        }
        return buildTopology({
            connections,
            groups,
            isGroup: name => groupByName.has(name),
            resolveExit: name => resolveProxyExit(name, groupByName),
            kindOf,
            formatRate,
            text: {
                others: t('topology.others'),
                connections: t('topology.connections'),
                idle: t('topology.idle'),
                lane: t('topology.lane'),
                headings: [t('topology.sources'), t('topology.groups'), t('topology.exits')],
            },
            sourceNode: (key, value, count) => ({
                title: key === INTERNAL_CONNECTIONS ? 'mihomo' : key === UNKNOWN_CONNECTIONS ? tc('filter.unknown') : key.startsWith('device:') ? key.slice(7) : key,
                sub: value >= 1 ? formatRate(value) : `${count} ${t('topology.connections')}`,
                tone: value >= 1 ? 'live' : 'quiet',
            }),
            groupNode: name => ({
                title: name,
                sub: `→ ${groupByName.get(name)?.now ?? ''}`,
                hue: color(name),
                target: { type: 'group', name },
            }),
            exitNode: (name, kind) => {
                const proxy = proxyMap.get(name)
                const history = proxy?.history ?? []
                const delay = history.length > 0 ? history[history.length - 1].delay : 0
                const failed = proxy?.alive === false || (history.length > 0 && delay === 0)
                let sub = proxy?.type ?? ''
                if (kind === 'direct') sub = t('topology.direct')
                else if (kind === 'reject') sub = t('reject')
                else if (delay > 0) sub = `${delay} ms`
                else if (failed) sub = t('timeout')
                return {
                    title: name,
                    sub,
                    tone: kind === 'direct' ? 'quiet' : kind === 'reject' ? 'bad' : failed ? 'bad' : delay > 0 ? delayStatus(delay) : 'idle',
                    target: proxy !== undefined && kind === 'proxy' ? { type: 'node', name } : undefined,
                    stamp: history.length > 0 ? `${history[history.length - 1].time}:${delay}` : undefined,
                }
            },
        })
    }, [connections, groups, groupByName, proxyMap, color, t, tc])

    const canvas = useRef<HTMLCanvasElement>(null)
    const tooltip = useRef<HTMLDivElement>(null)
    const renderer = useRef<TopologyRenderer>()
    useEffect(() => {
        if (canvas.current === null) return
        const instance = new TopologyRenderer(canvas.current, tooltip.current, { onPick: reveal })
        renderer.current = instance
        return () => {
            instance.destroy()
            renderer.current = undefined
        }
    }, [])
    useEffect(() => { renderer.current?.setModel(model) }, [model])

    const active = connections.length
    return (
        <div className="topology-live">
            <div className="topology-bar">
                <span className="topology-pill">
                    <span className={classnames('topology-live-dot', { 'is-idle': active === 0 })} aria-hidden="true" />
                    <span className="topology-pill-rate">↓ <b>{formatRate(rate.down)}</b></span>
                    <span className="topology-pill-rate">↑ <b>{formatRate(rate.up)}</b></span>
                    <span className="topology-pill-count"><b>{active}</b> {t('topology.connections')}</span>
                </span>
                <span className="topology-legend">
                    <span><i className="topology-key topology-key-group" />{t('topology.viaGroup')}</span>
                    <span><i className="topology-key topology-key-lane" />{t('topology.straight')}</span>
                    <span><i className="topology-key topology-key-idle" />{t('topology.idleOrRejected')}</span>
                </span>
                <span className="topology-hint">{t('topology.hint')}</span>
            </div>
            <div className="topology-stage" style={{ '--rows': model.rows } as React.CSSProperties}>
                <canvas ref={canvas} className="topology-canvas" role="img" aria-label={t('topology.label')} />
                <div ref={tooltip} className="topology-tip" aria-hidden="true"><b /><span /></div>
                {active === 0 && <span className="topology-empty">{t('topology.empty')}</span>}
            </div>
        </div>
    )
}
