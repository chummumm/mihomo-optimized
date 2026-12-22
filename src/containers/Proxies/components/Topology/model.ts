import type { TopologyLink, TopologyModel, TopologyNode, TopologyTone } from './draw'

// Turns the live connection list into the boxes, links and routes of the traffic
// map. Pure, so the shape of the map can be checked without a browser.
//
// A connection takes one of two routes, and the map must never leave any doubt
// about which: through a policy group (source → group → exit), or straight to its
// exit. Straight routes get a track of their own in the middle column, one per
// exit, so they are seen to pass the groups instead of disappearing behind them.

export const LIMITS = [5, 6, 6] as const
// Height of the pass-through lane, in the canvas and in rows of the map.
export const LANE_HEAD = 20
export const LANE_STEP = 13
export const LANE_FOOT = 8
const ROW = 54

export interface TopologyConnection {
    sourceKey: string
    downloadSpeed: number
    uploadSpeed: number
    chains?: string[]
    completed?: boolean
}

export interface TopologyInput {
    connections: readonly TopologyConnection[]
    // policy groups in the order of the configuration
    groups: ReadonlyArray<{ name: string }>
    isGroup: (name: string) => boolean
    // where a group leads right now, for the groups drawn without traffic
    resolveExit: (name: string) => string | undefined
    kindOf: (exit: string) => TopologyLink['kind']
    sourceNode: (key: string, rate: number, count: number) => { title: string, sub: string, tone: TopologyTone }
    groupNode: (name: string) => Pick<TopologyNode, 'title' | 'sub' | 'hue' | 'target'>
    exitNode: (name: string, kind: TopologyLink['kind']) => Pick<TopologyNode, 'title' | 'sub' | 'tone' | 'target' | 'stamp'>
    formatRate: (rate: number) => string
    text: { others: string, connections: string, idle: string, lane: string, headings: [string, string, string] }
}

interface Tally { rate: number, count: number }

function add (map: Map<string, Tally>, key: string, rate: number) {
    const entry = map.get(key)
    if (entry === undefined) map.set(key, { rate, count: 1 })
    else {
        entry.rate += rate
        entry.count++
    }
}

function rank (map: Map<string, Tally>) {
    return [...map.entries()].sort((a, b) => b[1].rate - a[1].rate || b[1].count - a[1].count)
}

export function laneRows (tracks: number) {
    return tracks === 0 ? 0 : (LANE_HEAD + tracks * LANE_STEP + LANE_FOOT + 12) / ROW
}

export function buildTopology (input: TopologyInput): TopologyModel {
    const { text } = input
    const sources = new Map<string, Tally>()
    const policies = new Map<string, Tally>()
    const exits = new Map<string, Tally>()
    // every distinct route with its traffic: source, group (empty for a straight route), exit
    const routes = new Map<string, { source: string, group: string, exit: string, rate: number, count: number }>()

    for (const connection of input.connections) {
        if (connection.completed === true) continue
        const rate = connection.downloadSpeed + connection.uploadSpeed
        const chains = connection.chains ?? []
        const exit = chains[0] ?? 'DIRECT'
        const outer = chains[chains.length - 1] ?? exit
        const group = outer !== exit && input.isGroup(outer) ? outer : ''
        add(sources, connection.sourceKey, rate)
        add(exits, exit, rate)
        if (group !== '') add(policies, group, rate)
        const key = JSON.stringify([connection.sourceKey, group, exit])
        const route = routes.get(key)
        if (route === undefined) routes.set(key, { source: connection.sourceKey, group, exit, rate, count: 1 })
        else {
            route.rate += rate
            route.count++
        }
    }

    // The busiest entries of a column are kept; the rest share one box.
    const keep = (ranked: Array<[string, Tally]>, limit: number) => ranked.length > limit + 1 ? ranked.slice(0, limit) : ranked
    const sourceRank = rank(sources)
    let groupRank = rank(policies)
    // With no traffic yet, still draw the configured groups and where they lead.
    if (groupRank.length === 0) groupRank = input.groups.slice(0, LIMITS[1]).map(group => [group.name, { rate: 0, count: 0 }])
    const idle: Array<[string, string]> = []
    for (const [name] of keep(groupRank, LIMITS[1])) {
        const exit = input.resolveExit(name)
        if (exit === undefined) continue
        if (!exits.has(exit)) exits.set(exit, { rate: 0, count: 0 })
        idle.push([name, exit])
    }
    const exitRank = rank(exits)

    // Which entries are shown follows traffic; where they stand does not. Boxes that
    // swapped places every second would make the links between them impossible to follow.
    const position = new Map(input.groups.map((group, index) => [group.name, index]))
    const shownSources = keep(sourceRank, LIMITS[0]).slice().sort((a, b) => {
        const device = Number(b[0].startsWith('device:')) - Number(a[0].startsWith('device:'))
        return device || a[0].localeCompare(b[0], 'en', { numeric: true })
    })
    const shownGroups = keep(groupRank, LIMITS[1]).slice().sort((a, b) =>
        (position.get(a[0]) ?? Infinity) - (position.get(b[0]) ?? Infinity) || a[0].localeCompare(b[0]))
    const keptExits = keep(exitRank, LIMITS[2])

    const nodes: TopologyNode[] = []
    const alias = new Map<string, string>()
    const names = new Map<string, string>()
    const place = (node: TopologyNode) => {
        nodes.push(node)
        names.set(node.id, node.title)
    }
    const placeRest = (column: 0 | 1 | 2, prefix: string, ranked: Array<[string, Tally]>, kept: number) => {
        const rest = ranked.slice(kept)
        if (rest.length === 0) return
        const id = `more:${column}`
        const rate = rest.reduce((sum, [, entry]) => sum + entry.rate, 0)
        const count = rest.reduce((sum, [, entry]) => sum + entry.count, 0)
        for (const [name] of rest) alias.set(`${prefix}${name}`, id)
        place({ id, column, kind: 'more', title: `${text.others} ${rest.length}`, sub: rate > 0 ? input.formatRate(rate) : `${count} ${text.connections}`, tone: 'quiet' })
    }

    for (const [key, entry] of shownSources) place({ id: `s:${key}`, column: 0, kind: 'source', ...input.sourceNode(key, entry.rate, entry.count) })
    placeRest(0, 's:', sourceRank, shownSources.length)
    const hues = new Map<string, string | undefined>()
    for (const [name] of shownGroups) {
        const node = input.groupNode(name)
        hues.set(`g:${name}`, node.hue)
        place({ id: `g:${name}`, column: 1, kind: 'group', tone: 'live', ...node })
    }
    placeRest(1, 'g:', groupRank, shownGroups.length)
    hues.set('more:1', 'var(--text-3)')

    for (const [name] of exitRank.slice(keptExits.length)) alias.set(`x:${name}`, 'more:2')
    const exitId = (name: string) => alias.get(`x:${name}`) ?? `x:${name}`
    const groupId = (name: string) => alias.get(`g:${name}`) ?? `g:${name}`

    // Exits stand level with what feeds them, which keeps links from crossing.
    // Straight routes run below the groups: to a node first, then direct, then rejected.
    const middle = new Map(nodes.filter(node => node.column === 1).map((node, index) => [node.id, index]))
    const below = { proxy: 0, direct: 0.3, reject: 0.6 }
    const feeders = new Map<string, Set<number>>()
    const feed = (exit: string, from: number) => {
        const set = feeders.get(exit) ?? new Set<number>()
        set.add(from)
        feeders.set(exit, set)
    }
    for (const route of routes.values()) {
        const id = exitId(route.exit)
        feed(id, route.group === '' ? middle.size + below[input.kindOf(route.exit)] : middle.get(groupId(route.group)) ?? 0)
    }
    for (const [name, exit] of idle) feed(exitId(exit), middle.get(groupId(name)) ?? 0)
    const level = (id: string) => {
        const from = [...feeders.get(id) ?? []]
        return from.length === 0 ? Infinity : from.reduce((sum, value) => sum + value, 0) / from.length
    }
    const shownExits = keptExits.slice().sort((a, b) => level(`x:${a[0]}`) - level(`x:${b[0]}`) || a[0].localeCompare(b[0]))
    for (const [name] of shownExits) place({ id: `x:${name}`, column: 2, kind: 'exit', ...input.exitNode(name, input.kindOf(name)) })
    placeRest(2, 'x:', exitRank, keptExits.length)

    const links = new Map<string, TopologyLink>()
    const paths = new Map<string, string[]>()
    const link = (from: string, to: string, rate: number, kind: TopologyLink['kind'], hue?: string) => {
        const key = `${from}>${to}`
        const entry = links.get(key)
        if (entry !== undefined) entry.rate += rate
        else links.set(key, { from, to, rate, kind, hue })
    }
    const path = (...ids: string[]) => { paths.set(ids.join('>'), ids) }
    const tracks = new Set<string>()
    for (const route of routes.values()) {
        const from = alias.get(`s:${route.source}`) ?? `s:${route.source}`
        const to = exitId(route.exit)
        const kind = input.kindOf(route.exit)
        if (route.group === '') {
            const track = `p:${to}`
            tracks.add(to)
            link(from, track, route.rate, kind)
            link(track, to, route.rate, kind)
            path(from, track, to)
        } else {
            const group = groupId(route.group)
            link(from, group, route.rate, kind, hues.get(group))
            link(group, to, route.rate, kind, hues.get(group))
            path(from, group, to)
        }
    }
    // A group without traffic still shows where it leads.
    for (const [name, exit] of idle) {
        const group = groupId(name)
        const to = exitId(exit)
        if (links.has(`${group}>${to}`)) continue
        link(group, to, 0, input.kindOf(exit), hues.get(group))
        path(group, to)
    }
    // Tracks follow the order of their exits, so they leave the lane without crossing.
    const lane = nodes.filter(node => node.column === 2 && tracks.has(node.id))
        .map<TopologyNode>(node => ({ id: `p:${node.id}`, column: 1, kind: 'pass', title: node.title, sub: text.lane, tone: 'quiet' }))
    nodes.push(...lane)

    // What a link says when it is pointed at: both of its ends by name.
    for (const item of links.values()) {
        const from = item.from.startsWith('p:') ? text.lane : names.get(item.from) ?? ''
        const to = names.get(item.to.startsWith('p:') ? item.to.slice(2) : item.to) ?? ''
        const rate = item.rate >= 1 ? input.formatRate(item.rate) : text.idle
        item.title = `${from} → ${to}`
        item.sub = item.to.startsWith('p:') ? `${text.lane} · ${rate}` : rate
    }

    const boxes = [0, 1, 2].map(column => nodes.filter(node => node.column === column && node.kind !== 'pass').length)
    return {
        nodes,
        links: [...links.values()],
        paths: [...paths.values()],
        rows: Math.max(3, boxes[0], boxes[1] + laneRows(lane.length), boxes[2]),
        headings: text.headings,
        lane: text.lane,
    }
}
