using System.Net;
using System.Text.Json;
using Mihomo.Desktop.Services;

namespace Mihomo.Desktop.Controls;

internal sealed record ProxyLatency(double Delay, double Mean, string Stamp);
internal sealed record ProxyNodeInfo(string Name, string Type, bool Udp, bool? Alive, IReadOnlyList<ProxyLatency> History, string Now, IReadOnlyList<string> Members)
{
    public bool IsGroup => Members.Count > 0 || Type is "Selector" or "URLTest" or "Fallback" or "LoadBalance";
    public bool CanTest => Name is not ("DIRECT" or "REJECT" or "REJECT-DROP" or "PASS") && Type is not ("Direct" or "Reject" or "RejectDrop" or "Pass");
    public double Delay => History.LastOrDefault()?.Delay ?? 0;
    public bool Failed => Alive == false || (History.Count > 0 && Delay <= 0);
    public string Tone => Failed ? "bad" : Delay <= 0 ? "idle" : Delay <= 260 ? "good" : Delay <= 600 ? "warn" : "bad";
    public string DelayLabel => Failed ? L.T("超时") : Delay > 0 ? $"{Delay:0.#} ms" : "—";
    public static ProxyNodeInfo From(string name, JsonElement value) => new(name, value.Text("type"), value.Bool("udp"), value.Get("alive").ValueKind is JsonValueKind.True or JsonValueKind.False ? value.Bool("alive") : null,
        value.Get("history").Items().TakeLast(10).Select(item => new ProxyLatency(item.Number("delay"), item.Number("meanDelay"), item.Text("time") + ":" + item.Number("delay"))).ToArray(), value.Text("now"), value.Get("all").Items().Select(item => item.Text()).ToArray());
    public static string? ResolveExit(string name, IReadOnlyDictionary<string, ProxyNodeInfo> nodes)
    {
        var visited = new HashSet<string>(StringComparer.Ordinal);
        while (name.Length > 0)
        {
            if (!visited.Add(name)) return null;
            if (!nodes.TryGetValue(name, out var next) || !next.IsGroup) return name;
            name = next.Now;
        }
        return null;
    }
}

internal sealed record TopologyNode(string Id, int Column, string Kind, string Title, string Subtitle, string Tone, string? Target = null, string? Stamp = null, int? GroupColor = null);
/// <summary>GroupColor is the line of the policy group a link belongs to; a route without a group has none.</summary>
internal sealed record TopologyLink(string From, string To, double Rate, string Kind, int? GroupColor = null, string Title = "", string Subtitle = "");
internal sealed record TopologyModel(IReadOnlyList<TopologyNode> Nodes, IReadOnlyList<TopologyLink> Links, IReadOnlyList<string[]> Paths, double Rows, int Connections)
{
    // Height of the pass-through lane, in DIPs. A map row is 54.
    internal const double LaneHead = 22, LaneStep = 13, LaneFoot = 8;
    internal static double LaneHeight(int tracks) => tracks == 0 ? 0 : LaneHead + tracks * LaneStep + LaneFoot;
    public static readonly TopologyModel Empty = new([], [], [], 3, 0);
}

/// <summary>
/// Builds the source → policy → exit map; the web dashboard's Topology/model.ts follows the same rules.
/// A route without a policy group gets a track of its own in the middle column (kind "pass", one per exit),
/// so a link never has to run behind a group it has nothing to do with.
/// </summary>
internal sealed class ProxyTopologyModelBuilder
{
    private Dictionary<string, (double Upload, double Download)> previous = new(StringComparer.Ordinal);
    private readonly Dictionary<string, double> rates = new(StringComparer.Ordinal);
    private long? sampledAt;
    private JsonElement snapshot;
    private sealed record Tally(double Rate, int Count);

    public void Clear() { previous.Clear(); rates.Clear(); sampledAt = null; snapshot = default; }
    public void Sample(JsonElement value)
    {
        var now = Environment.TickCount64;
        var elapsed = sampledAt.HasValue ? Math.Max(.05, (now - sampledAt.Value) / 1000d) : 0;
        var current = new Dictionary<string, (double Upload, double Download)>(StringComparer.Ordinal);
        rates.Clear();
        foreach (var connection in value.Get("connections").Items())
        {
            var id = connection.Text("id"); var upload = connection.Number("upload"); var download = connection.Number("download");
            current[id] = (upload, download);
            rates[id] = elapsed > 0 && previous.TryGetValue(id, out var old) ? (Math.Max(0, upload - old.Upload) + Math.Max(0, download - old.Download)) / elapsed : 0;
        }
        previous = current; sampledAt = now; snapshot = value;
    }

    public TopologyModel Build(IReadOnlyDictionary<string, ProxyNodeInfo> proxies, IEnumerable<ProxyNodeInfo> configuredGroups)
    {
        var configured = configuredGroups.ToArray();
        var groupColors = configured.Select((item, index) => (item.Name, Index: index % 9)).ToDictionary(item => item.Name, item => item.Index, StringComparer.Ordinal);
        var sources = new Dictionary<string, Tally>(StringComparer.Ordinal);
        var policies = new Dictionary<string, Tally>(StringComparer.Ordinal);
        var exits = new Dictionary<string, Tally>(StringComparer.Ordinal);
        // Every distinct route and its traffic. An empty group is a route straight to its exit.
        var routes = new Dictionary<(string Source, string Group, string Exit), double>();
        var active = 0;
        foreach (var connection in snapshot.Get("connections").Items())
        {
            if (connection.Bool("completed")) continue;
            active++; var rate = rates.GetValueOrDefault(connection.Text("id"));
            var chain = connection.Get("chains").Items().Select(item => item.Text()).ToArray();
            var exit = chain.FirstOrDefault() ?? "DIRECT"; var outer = chain.LastOrDefault() ?? exit;
            var group = outer != exit && proxies.TryGetValue(outer, out var policy) && policy.IsGroup ? outer : "";
            var source = SourceKey(connection); Add(sources, source, rate); Add(exits, exit, rate); if (group.Length > 0) Add(policies, group, rate);
            routes[(source, group, exit)] = routes.GetValueOrDefault((source, group, exit)) + rate;
        }
        var sourceRank = Rank(sources); var groupRank = Rank(policies);
        if (groupRank.Count == 0) groupRank = configured.Take(6).Select(item => new KeyValuePair<string, Tally>(item.Name, new Tally(0, 0))).ToList();
        var idle = new List<(string Group, string Exit)>();
        foreach (var entry in Kept(groupRank, 6))
        {
            if (ProxyNodeInfo.ResolveExit(entry.Key, proxies) is not { } exit) continue;
            exits.TryAdd(exit, new Tally(0, 0)); idle.Add((entry.Key, exit));
        }
        var exitRank = Rank(exits);

        // Traffic decides which entries are shown, not where they stand. Boxes that traded
        // places every second would make the links between them impossible to follow.
        var position = configured.Select((item, index) => (item.Name, Index: index)).ToDictionary(item => item.Name, item => item.Index, StringComparer.Ordinal);
        var nodes = new List<TopologyNode>(); var aliases = new Dictionary<string, string>(StringComparer.Ordinal);
        foreach (var (name, tally) in Kept(sourceRank, 5).OrderBy(item => SourceOrder(item.Key), StringComparer.Ordinal))
            nodes.Add(new("s:" + name, 0, "source", name == "internal" ? "mihomo" : name == "unknown" ? L.T("未知来源") : name[7..], tally.Rate >= 1 ? Ui.Bytes(tally.Rate) + "/s" : L.F("{0} 个连接", tally.Count), tally.Rate >= 1 ? "live" : "quiet"));
        PlaceRest(0, "s:", sourceRank, 5);
        foreach (var (name, _) in Kept(groupRank, 6).OrderBy(item => position.GetValueOrDefault(item.Key, int.MaxValue)).ThenBy(item => item.Key, StringComparer.Ordinal))
            nodes.Add(new("g:" + name, 1, "group", name, "→ " + (proxies.GetValueOrDefault(name)?.Now ?? ""), name == "GLOBAL" ? "quiet" : "live", name, GroupColor: groupColors.TryGetValue(name, out var color) ? color : null));
        PlaceRest(1, "g:", groupRank, 6);

        // Exits stand level with what feeds them, which keeps links from crossing. Straight
        // routes run below the groups: to a node first, then direct, then rejected.
        foreach (var entry in exitRank.Skip(Kept(exitRank, 6).Count)) aliases["x:" + entry.Key] = "more:2";
        var middle = nodes.Where(item => item.Column == 1).Select((item, index) => (item.Id, Index: index)).ToDictionary(item => item.Id, item => item.Index, StringComparer.Ordinal);
        var feeders = new Dictionary<string, HashSet<double>>(StringComparer.Ordinal);
        foreach (var route in routes.Keys)
            Feed(ExitId(route.Exit), route.Group.Length > 0 ? middle.GetValueOrDefault(GroupId(route.Group)) : middle.Count + Kind(route.Exit) switch { "direct" => .3, "reject" => .6, _ => 0 });
        foreach (var (group, exit) in idle) Feed(ExitId(exit), middle.GetValueOrDefault(GroupId(group)));
        foreach (var (name, _) in Kept(exitRank, 6).OrderBy(item => feeders.TryGetValue("x:" + item.Key, out var from) ? from.Average() : double.MaxValue).ThenBy(item => item.Key, StringComparer.Ordinal))
        {
            proxies.TryGetValue(name, out var proxy); var kind = Kind(name);
            var subtitle = kind == "direct" ? L.T("直连") : kind == "reject" ? L.T("拒绝") : proxy?.History.Count > 0 ? proxy.DelayLabel : proxy?.Type ?? "";
            nodes.Add(new("x:" + name, 2, "exit", name, subtitle, kind == "direct" ? "quiet" : kind == "reject" ? "bad" : proxy?.Tone ?? "idle", kind == "proxy" && proxy is not null ? name : null, proxy?.History.LastOrDefault()?.Stamp));
        }
        PlaceRest(2, "x:", exitRank, 6);

        var links = new Dictionary<(string From, string To), TopologyLink>(); var paths = new Dictionary<string, string[]>(StringComparer.Ordinal); var straight = new HashSet<string>(StringComparer.Ordinal);
        foreach (var (route, rate) in routes)
        {
            var from = aliases.GetValueOrDefault("s:" + route.Source, "s:" + route.Source); var to = ExitId(route.Exit); var kind = Kind(route.Exit);
            var through = route.Group.Length > 0 ? GroupId(route.Group) : "p:" + to; int? line = route.Group.Length > 0 && groupColors.TryGetValue(route.Group, out var value) && through != "more:1" ? value : null;
            if (route.Group.Length == 0) straight.Add(to);
            Connect(from, through, rate, kind, line); Connect(through, to, rate, kind, line); Trace(from, through, to);
        }
        foreach (var (name, exit) in idle)
        {
            var group = GroupId(name); var to = ExitId(exit); if (links.ContainsKey((group, to))) continue;
            Connect(group, to, 0, Kind(exit), groupColors.TryGetValue(name, out var value) ? value : null); Trace(group, to);
        }
        var names = nodes.ToDictionary(item => item.Id, item => item.Title, StringComparer.Ordinal); var lane = L.T("直达出口");
        // Tracks follow the order of their exits, so they leave the lane without crossing.
        var tracks = nodes.Where(item => item.Column == 2 && straight.Contains(item.Id)).Select(item => new TopologyNode("p:" + item.Id, 1, "pass", item.Title, lane, "quiet")).ToArray();
        var described = links.Values.Select(link =>
        {
            var reading = link.Rate >= 1 ? Ui.Bytes(link.Rate) + "/s" : L.T("暂无流量"); var joins = link.To.StartsWith("p:", StringComparison.Ordinal);
            return link with
            {
                Title = (link.From.StartsWith("p:", StringComparison.Ordinal) ? lane : names.GetValueOrDefault(link.From, "")) + " → " + names.GetValueOrDefault(joins ? link.To[2..] : link.To, ""),
                Subtitle = joins ? lane + " · " + reading : reading
            };
        }).ToArray();
        double[] boxes = [.. Enumerable.Range(0, 3).Select(column => (double)nodes.Count(item => item.Column == column))];
        if (tracks.Length > 0) boxes[1] += (TopologyModel.LaneHeight(tracks.Length) + 12) / 54;
        return new([.. nodes, .. tracks], described, [.. paths.Values], Math.Max(3, boxes.Max()), active);

        string Kind(string exit) => exit is "DIRECT" || proxies.GetValueOrDefault(exit)?.Type == "Direct" ? "direct" : exit is "REJECT" or "REJECT-DROP" || proxies.GetValueOrDefault(exit)?.Type is "Reject" or "RejectDrop" ? "reject" : "proxy";
        string ExitId(string name) => aliases.GetValueOrDefault("x:" + name, "x:" + name);
        string GroupId(string name) => aliases.GetValueOrDefault("g:" + name, "g:" + name);
        void Feed(string exit, double from) { if (!feeders.TryGetValue(exit, out var set)) feeders[exit] = set = []; set.Add(from); }
        void Connect(string from, string to, double rate, string kind, int? line) => links[(from, to)] = links.TryGetValue((from, to), out var old) ? old with { Rate = old.Rate + rate } : new(from, to, rate, kind, line);
        void Trace(params string[] ids) => paths[string.Join('>', ids)] = ids;
        void PlaceRest(int column, string prefix, List<KeyValuePair<string, Tally>> ranked, int limit)
        {
            var rest = ranked.Skip(Kept(ranked, limit).Count).ToArray(); if (rest.Length == 0) return;
            var id = "more:" + column; var rate = rest.Sum(item => item.Value.Rate);
            nodes.Add(new(id, column, "more", L.F("其他 {0} 项", rest.Length), rate >= 1 ? Ui.Bytes(rate) + "/s" : L.F("{0} 个连接", rest.Sum(item => item.Value.Count)), "quiet"));
            foreach (var entry in rest) aliases[prefix + entry.Key] = id;
        }
    }
    // The busiest entries of a column; the rest share one box, but never just one of them.
    private static List<KeyValuePair<string, Tally>> Kept(List<KeyValuePair<string, Tally>> ranked, int limit) => ranked.Count > limit + 1 ? ranked.GetRange(0, limit) : ranked;
    // Devices by address, so 192.168.1.8 stands before 192.168.1.20; the core and unknown sources last.
    private static string SourceOrder(string key)
    {
        if (!key.StartsWith("device:", StringComparison.Ordinal)) return "~" + key;
        if (!IPAddress.TryParse(key[7..].Split('%', 2)[0], out var address)) return key;
        var bytes = address.GetAddressBytes(); return "device:" + bytes.Length.ToString("D2") + Convert.ToHexString(bytes) + key;
    }
    private static void Add(Dictionary<string, Tally> map, string key, double rate) => map[key] = map.TryGetValue(key, out var value) ? new(value.Rate + rate, value.Count + 1) : new(rate, 1);
    private static List<KeyValuePair<string, Tally>> Rank(Dictionary<string, Tally> values) => values.OrderByDescending(item => item.Value.Rate).ThenByDescending(item => item.Value.Count).ToList();
    private static string SourceKey(JsonElement connection)
    {
        if (connection.Bool("dns")) return "internal";
        var metadata = connection.Get("metadata"); var source = metadata.Text("sourceIP"); var split = source.Split('%', 2);
        if (IPAddress.TryParse(split[0], out var address) && !address.Equals(IPAddress.Any) && !address.Equals(IPAddress.IPv6Any) && !(address.IsIPv4MappedToIPv6 && address.MapToIPv4().Equals(IPAddress.Any)))
            return "device:" + address + (split.Length == 2 ? "%" + split[1] : "");
        return metadata.Text("type") == "Inner" ? "internal" : "unknown";
    }
}
