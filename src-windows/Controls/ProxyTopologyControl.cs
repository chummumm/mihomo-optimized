using System.Diagnostics;
using System.Windows;
using System.Windows.Automation;
using System.Windows.Automation.Peers;
using System.Windows.Controls;
using System.Windows.Input;
using System.Windows.Media;
using System.Windows.Media.Animation;
using System.Windows.Media.Effects;
using System.Windows.Shapes;
using System.Windows.Threading;
using Mihomo.Desktop.Services;

namespace Mihomo.Desktop.Controls;

/// <summary>
/// The live traffic map, rendered with WPF paths and native, focusable node buttons. Every link shows
/// plainly where it ends: an arrowhead with its own place on the edge of a box, the colour of its policy
/// group on both sides of it, and an open lane below the groups for the routes that use none.
/// </summary>
internal sealed class ProxyTopologyControl : Grid
{
    private readonly Canvas boxes = new();
    private readonly LinkSurface lines;
    private readonly Dictionary<string, NodeView> views = new(StringComparer.Ordinal);
    private readonly Dictionary<(string From, string To), LinkView> links = [];
    private readonly List<Particle> particles = [];
    private readonly TextBlock[] headings = [Ui.Label("来源", 11), Ui.Label("策略组", 11), Ui.Label("出口", 11)];
    private readonly DispatcherTimer timer = new(DispatcherPriority.Render) { Interval = TimeSpan.FromMilliseconds(1000d / 60) };
    private readonly Stopwatch clock = Stopwatch.StartNew();
    private TopologyModel model = TopologyModel.Empty;
    private bool active, compact, narrow;
    private string? hovered;
    private (string From, string To)? hoveredLink;
    // Everything on the routes through what is pointed at, from source to exit.
    private (HashSet<string> Nodes, HashSet<(string From, string To)> Links)? focus;
    private readonly TextBlock linkTitle = Ui.Text("", 12), linkSubtitle = Ui.Muted("", 12);
    private readonly ToolTip linkTip;
    private double lastFrame;
    private double boxWidth = 180, boxHeight = 42, laneTop = double.NaN, laneBottom = double.NaN;
    private double[] columns = [2, 2, 2];
    // The height of each track through the middle column, by node id.
    private readonly Dictionary<string, double> lanes = new(StringComparer.Ordinal);
    public event Action<string, string>? Picked;
    protected override AutomationPeer OnCreateAutomationPeer() => new FrameworkElementAutomationPeer(this);

    public ProxyTopologyControl()
    {
        this.Id("ProxyTopology"); ClipToBounds = false;
        lines = new LinkSurface(this); Children.Add(lines); Children.Add(boxes);
        // A transparent surface, so that pointing near a link reaches this control.
        Background = Brushes.Transparent; linkTitle.LineHeight = linkSubtitle.LineHeight = 16;
        linkTip = new ToolTip { Content = Ui.Column(linkTitle, linkSubtitle), MaxWidth = 320, Padding = new Thickness(8, 6, 8, 8), PlacementTarget = this, Placement = System.Windows.Controls.Primitives.PlacementMode.Relative, IsHitTestVisible = false };
        MouseMove += (_, args) => PointAt(args.GetPosition(this)); MouseLeave += (_, _) => PointAt(null);
        foreach (var heading in headings) { heading.IsHitTestVisible = false; heading.Tabular(); heading.SetResourceReference(TextBlock.ForegroundProperty, "TextTertiaryBrush"); boxes.Children.Add(heading); }
        SizeChanged += (_, _) => { Place(); Wake(); }; IsVisibleChanged += (_, _) => Wake(); timer.Tick += (_, _) => Tick();
        L.Changed += () => { UpdateLabels(); lines.InvalidateVisual(); };
    }
    internal void SetCompact(bool value) { if (compact == value) return; compact = value; Place(); Wake(); }
    public void SetActive(bool value)
    {
        active = value;
        if (!value)
        {
            timer.Stop(); PointAt(null); hovered = null; particles.Clear();
            foreach (var view in views.Values) { view.X = view.TargetX; view.Y = view.TargetY; view.Alpha = view.TargetAlpha; PlaceButton(view); }
            foreach (var link in links.Values) link.Alpha = link.Goal;
            Prune(); SetFocus();
        }
        Wake();
    }
    public void SetModel(TopologyModel value)
    {
        model = value; var boxed = value.Nodes.Where(item => item.Kind != "pass").ToArray(); var desired = boxed.Select(item => item.Id).ToHashSet(StringComparer.Ordinal);
        foreach (var pair in views) if (!desired.Contains(pair.Key)) { pair.Value.TargetAlpha = 0; pair.Value.Button.IsHitTestVisible = false; }
        foreach (var node in boxed)
        {
            if (!views.TryGetValue(node.Id, out var view))
            {
                view = new NodeView(node); views[node.Id] = view; boxes.Children.Add(view.Button); var id = node.Id;
                view.Button.MouseEnter += (_, _) => SetHover(id); view.Button.MouseLeave += (_, _) => SetHover(null); view.Button.GotKeyboardFocus += (_, _) => SetHover(id); view.Button.LostKeyboardFocus += (_, _) => SetHover(null);
                view.Button.Click += (_, _) => { var current = views.GetValueOrDefault(id)?.Node; if (current?.Target is { } target) Picked?.Invoke(current.Kind == "group" ? "focus-group" : "focus-node", target); };
            }
            var before = view.Node.Stamp; view.Node = node; view.TargetAlpha = 1; view.Button.IsHitTestVisible = true;
            view.Title.Text = node.Title; view.Subtitle.Text = node.Subtitle; view.TipTitle.Text = node.Title; view.TipSubtitle.Text = node.Subtitle;
            AutomationProperties.SetName(view.Button, node.Title + " · " + node.Subtitle); view.Button.Focusable = node.Target is not null; view.Button.Cursor = node.Target is not null ? Cursors.Hand : Cursors.Arrow;
            view.Button.Id(node.Kind == "group" ? "TopologyGroup_" + node.Title : node.Kind == "exit" ? "TopologyNode_" + node.Title : "TopologySource_" + node.Title);
            var mark = node.Kind == "group" && node.GroupColor.HasValue ? "Line" + node.GroupColor.Value + "Brush" : ProxyVisuals.Tone(node.Tone);
            view.Marker.SetResourceReference(Shape.FillProperty, mark); view.Marker.RadiusX = view.Marker.RadiusY = node.Kind == "group" ? 2 : 4;
            view.Ping.SetResourceReference(Shape.StrokeProperty, mark);
            if (before is not null && node.Stamp != before && node.Kind != "group" && ProxyVisuals.Animate)
            {
                var duration = TimeSpan.FromMilliseconds(800); var centerX = narrow ? 10 : 13; var centerY = boxHeight / 2;
                view.Ping.BeginAnimation(WidthProperty, new DoubleAnimation(8, 36, duration)); view.Ping.BeginAnimation(HeightProperty, new DoubleAnimation(8, 36, duration));
                view.Ping.BeginAnimation(Canvas.LeftProperty, new DoubleAnimation(centerX - 4, centerX - 18, duration)); view.Ping.BeginAnimation(Canvas.TopProperty, new DoubleAnimation(centerY - 4, centerY - 18, duration));
                view.Ping.BeginAnimation(OpacityProperty, new DoubleAnimation(1, 0, duration));
            }
        }
        var wantedLinks = value.Links.Select(link => (link.From, link.To)).ToHashSet();
        foreach (var item in links) if (!wantedLinks.Contains(item.Key)) item.Value.Goal = 0;
        foreach (var link in value.Links)
        {
            if (!links.TryGetValue((link.From, link.To), out var view)) links[(link.From, link.To)] = view = new LinkView(link);
            view.Link = link; view.Goal = 1;
        }
        Place(); UpdateLabels(); if (!active || !ProxyVisuals.Animate) { foreach (var view in views.Values) view.Alpha = view.TargetAlpha; foreach (var link in links.Values) link.Alpha = link.Goal; Prune(); }
        SetFocus(); Wake();
    }
    public void RefreshPalette() { ApplyHover(); lines.InvalidateVisual(); Wake(); }
    private void UpdateLabels() => AutomationProperties.SetName(this, L.F("实时流量拓扑，{0} 个连接", model.Connections));
    private void Place()
    {
        if (ActualWidth <= 0) return;
        narrow = ActualWidth < 620; boxWidth = narrow ? Math.Max(78, ActualWidth * .25) : Math.Min(200, (ActualWidth - 4) / 4.3); boxHeight = narrow ? 36 : 42;
        columns = [2d, (ActualWidth - boxWidth) / 2, ActualWidth - 2 - boxWidth]; Height = Math.Ceiling((compact ? 30 : 32) + Math.Max(3, model.Rows) * (compact ? 46 : 54));
        var tracks = model.Nodes.Where(item => item.Kind == "pass").ToArray(); var laneHeight = TopologyModel.LaneHeight(tracks.Length); lanes.Clear(); laneTop = laneBottom = double.NaN;
        for (var column = 0; column < 3; column++)
        {
            headings[column].Measure(new Size(boxWidth, double.PositiveInfinity));
            Canvas.SetLeft(headings[column], columns[column] + 2); Canvas.SetTop(headings[column], 10 - headings[column].DesiredSize.Height / 2); headings[column].MaxWidth = boxWidth;
            var members = model.Nodes.Where(item => item.Column == column && item.Kind != "pass").ToArray();
            // The lane takes its place below the groups like one more, differently sized, box.
            var lane = column == 1 ? laneHeight : 0; var gap = Math.Max(0, (Height - 30 - members.Length * boxHeight - lane) / Math.Max(1, members.Length + (lane > 0 ? 1 : 0)));
            for (var index = 0; index < members.Length; index++)
            {
                var view = views[members[index].Id]; view.TargetX = columns[column]; view.TargetY = 26 + gap / 2 + index * (boxHeight + gap);
                view.Button.Width = boxWidth; view.Button.Height = boxHeight; view.Title.FontSize = narrow ? 11 : 12; view.Subtitle.FontSize = narrow ? 10 : 11;
                view.Title.Width = view.Subtitle.Width = Math.Max(0, boxWidth - (narrow ? 25 : 33));
                Canvas.SetLeft(view.Title, narrow ? 20 : 25); Canvas.SetTop(view.Title, boxHeight / 2 - (narrow ? 1 : 2) - view.Title.FontFamily.Baseline * view.Title.FontSize);
                Canvas.SetLeft(view.Subtitle, narrow ? 20 : 25); Canvas.SetTop(view.Subtitle, boxHeight / 2 + (narrow ? 11 : 13) - view.Subtitle.FontFamily.Baseline * view.Subtitle.FontSize);
                var size = view.Node.Kind == "group" ? 8 : view.Node.Kind == "more" ? 4.8 : 6.4; view.Marker.Width = view.Marker.Height = size;
                Canvas.SetLeft(view.Marker, (narrow ? 10 : 13) - size / 2); Canvas.SetTop(view.Marker, boxHeight / 2 - size / 2);
                Canvas.SetLeft(view.Ping, (narrow ? 10 : 13) - 4); Canvas.SetTop(view.Ping, boxHeight / 2 - 4);
                if (double.IsNaN(view.X) || !active || !ProxyVisuals.Animate) { view.X = view.TargetX; view.Y = view.TargetY; PlaceButton(view); }
            }
            if (lane <= 0) continue;
            laneTop = Math.Round(26 + members.Length * (boxHeight + gap) + gap / 2); laneBottom = laneTop + lane;
            for (var index = 0; index < tracks.Length; index++) lanes[tracks[index].Id] = laneTop + TopologyModel.LaneHead + (index + .5) * TopologyModel.LaneStep;
        }
        AssignPorts(); lines.InvalidateVisual();
    }
    /// <summary>Shares out each box edge among its links in the order of their far ends, so neighbours do not cross on the way in.</summary>
    private void AssignPorts()
    {
        double Middle(string id) => lanes.TryGetValue(id, out var track) ? track : views.TryGetValue(id, out var view) ? view.TargetY + boxHeight / 2 : 0;
        void Share(IEnumerable<IGrouping<string, LinkView>> edges, Func<LinkView, string> far, Action<LinkView, double> assign)
        {
            foreach (var edge in edges)
            {
                var ordered = edge.OrderBy(item => Middle(far(item))).ToArray(); var step = ordered.Length < 2 || lanes.ContainsKey(edge.Key) ? 0 : Math.Min(9, (boxHeight - 14) / (ordered.Length - 1));
                for (var index = 0; index < ordered.Length; index++) assign(ordered[index], (index - (ordered.Length - 1) / 2d) * step);
            }
        }
        var current = links.Values.Where(item => item.Goal > 0).ToArray();
        Share(current.GroupBy(item => item.Link.From, StringComparer.Ordinal), item => item.Link.To, (item, offset) => { item.OutGoal = offset; if (double.IsNaN(item.Out) || !active || !ProxyVisuals.Animate) item.Out = offset; });
        Share(current.GroupBy(item => item.Link.To, StringComparer.Ordinal), item => item.Link.From, (item, offset) => { item.IntoGoal = offset; if (double.IsNaN(item.Into) || !active || !ProxyVisuals.Animate) item.Into = offset; });
    }
    private void PlaceButton(NodeView view)
    {
        var dpi = VisualTreeHelper.GetDpi(this).DpiScaleX; Canvas.SetLeft(view.Button, Math.Round(view.X * dpi) / dpi); Canvas.SetTop(view.Button, Math.Round(view.Y * dpi) / dpi);
    }
    private bool Related(string id) => focus is not { } lit || lit.Nodes.Contains(id);
    private bool Related(TopologyLink link) => focus is not { } lit || lit.Links.Contains((link.From, link.To));
    private void SetHover(string? id) { hovered = id; if (id is not null) { hoveredLink = null; linkTip.IsOpen = false; } SetFocus(); Wake(); }
    private void PointAt(Point? point)
    {
        var hit = hovered is null && active && point is { } at ? lines.HitLink(at) : null;
        if (hit is { } key && links.TryGetValue(key, out var link))
        {
            linkTitle.Text = link.Link.Title; linkSubtitle.Text = link.Link.Subtitle; linkTip.HorizontalOffset = point!.Value.X + 12; linkTip.VerticalOffset = point.Value.Y + 16; linkTip.IsOpen = true;
        }
        else linkTip.IsOpen = false;
        if (hit == hoveredLink) return; hoveredLink = hit; SetFocus(); Wake();
    }
    private void SetFocus()
    {
        if (hovered is null && hoveredLink is null) focus = null;
        else
        {
            var nodes = new HashSet<string>(StringComparer.Ordinal); var lit = new HashSet<(string From, string To)>(); if (hovered is not null) nodes.Add(hovered);
            foreach (var path in model.Paths)
            {
                var steps = path.Zip(path.Skip(1)).ToArray();
                if (hovered is not null ? !path.Contains(hovered) : !steps.Contains(hoveredLink!.Value)) continue;
                nodes.UnionWith(path); lit.UnionWith(steps);
            }
            focus = (nodes, lit);
        }
        ApplyHover(); lines.InvalidateVisual();
    }
    private bool Dark => TryFindResource("PanelSolidBrush") is SolidColorBrush brush && (.2126 * brush.Color.R + .7152 * brush.Color.G + .0722 * brush.Color.B) / 255 < .45;
    private void ApplyHover()
    {
        foreach (var view in views.Values)
        {
            var hot = view.Node.Id == hovered; view.Button.Opacity = view.Alpha * (Related(view.Node.Id) ? 1 : .45);
            view.Button.SetResourceReference(Control.BorderBrushProperty, hot ? "AccentBrush" : "NodeStrokeBrush");
            // Canvas shadowBlur 16/8 denotes sigma 8/4; WPF uses a three-sigma radius.
            view.Button.Effect = hot && Dark && !SystemParameters.HighContrast && TryFindResource("AccentBrush") is SolidColorBrush accent ? new DropShadowEffect { Color = accent.Color, BlurRadius = 24, ShadowDepth = 0, Opacity = .65 } : null;
            view.Marker.Effect = Dark && view.Node.Kind != "group" && !SystemParameters.HighContrast && view.Marker.Fill is SolidColorBrush color ? new DropShadowEffect { Color = color.Color, BlurRadius = 12, ShadowDepth = 0, Opacity = .7 } : null;
        }
    }
    private void Wake()
    {
        if (!active || !IsVisible || !ProxyVisuals.Animate) { timer.Stop(); Place(); lines.InvalidateVisual(); return; }
        if (!timer.IsEnabled) { lastFrame = clock.Elapsed.TotalSeconds; timer.Start(); }
    }
    private void Tick()
    {
        if (!active || !IsVisible || !ProxyVisuals.Animate) { timer.Stop(); return; }
        var now = clock.Elapsed.TotalSeconds; var dt = Math.Clamp(now - lastFrame, 0, .05); var ease = Math.Min(1, dt * 9); lastFrame = now; var moving = false;
        foreach (var view in views.Values)
        {
            view.X += (view.TargetX - view.X) * ease; view.Y += (view.TargetY - view.Y) * ease; view.Alpha += (view.TargetAlpha - view.Alpha) * Math.Min(1, dt * 6);
            if (Math.Abs(view.X - view.TargetX) <= .3) view.X = view.TargetX; if (Math.Abs(view.Y - view.TargetY) <= .3) view.Y = view.TargetY; if (Math.Abs(view.Alpha - view.TargetAlpha) <= .01) view.Alpha = view.TargetAlpha;
            moving |= view.X != view.TargetX || view.Y != view.TargetY || view.Alpha != view.TargetAlpha; PlaceButton(view); view.Button.Opacity = view.Alpha * (Related(view.Node.Id) ? 1 : .45);
        }
        foreach (var link in links.Values)
        {
            link.Out += (link.OutGoal - link.Out) * ease; link.Into += (link.IntoGoal - link.Into) * ease; if (Math.Abs(link.OutGoal - link.Out) <= .2) link.Out = link.OutGoal; if (Math.Abs(link.IntoGoal - link.Into) <= .2) link.Into = link.IntoGoal; moving |= link.Out != link.OutGoal || link.Into != link.IntoGoal;
            link.Alpha += (link.Goal - link.Alpha) * Math.Min(1, dt * 4); if (Math.Abs(link.Goal - link.Alpha) <= .01) link.Alpha = link.Goal; moving |= link.Alpha != link.Goal;
            if (link.Link.Rate <= 0 || link.Alpha <= .02 || link.Link.Kind == "reject") continue;
            var weight = Weight(link.Link.Rate); link.Spawn += dt * (.5 + weight * 7.5); moving = true;
            while (link.Spawn > 1) { link.Spawn--; particles.Add(new Particle(link, .32 + Random.Shared.NextDouble() * .22 + weight * .35, 1.1 + weight * 1.5)); }
        }
        foreach (var particle in particles) particle.T += dt * particle.Speed;
        particles.RemoveAll(item => item.T >= 1 || item.Link.Alpha < .02); if (particles.Count > 800) particles.RemoveRange(0, particles.Count - 800);
        moving |= particles.Count > 0; Prune(); lines.InvalidateVisual(); if (!moving) timer.Stop();
    }
    private void Prune()
    {
        foreach (var id in views.Keys.Where(id => views[id].TargetAlpha == 0 && views[id].Alpha < .02).ToArray()) { boxes.Children.Remove(views[id].Button); views.Remove(id); }
        foreach (var id in links.Keys.Where(id => links[id].Goal == 0 && links[id].Alpha < .02).ToArray()) links.Remove(id);
    }
    private static double Weight(double rate) => rate > 0 ? Math.Min(1, Math.Log10(1 + rate / 2048) / 3.2) : 0;
    private sealed class LinkView(TopologyLink link) { public TopologyLink Link = link; public double Alpha, Goal = 1, Spawn = Random.Shared.NextDouble(), Out = double.NaN, Into = double.NaN, OutGoal, IntoGoal; }
    private sealed class Particle(LinkView link, double speed, double radius) { public readonly LinkView Link = link; public readonly double Speed = speed, Radius = radius; public double T; }
    private sealed class NodeView
    {
        public TopologyNode Node;
        public readonly Button Button = new() { Padding = new Thickness(0), Style = ProxyVisuals.Style("Graph"), HorizontalContentAlignment = HorizontalAlignment.Stretch, VerticalContentAlignment = VerticalAlignment.Stretch, BorderThickness = new Thickness(1), MinWidth = 0, MinHeight = 0 };
        public readonly TextBlock Title = Ui.Text("", 12, true), Subtitle = Ui.Muted("", 11), TipTitle = Ui.Text("", 12), TipSubtitle = Ui.Muted("", 12);
        public readonly Rectangle Marker = new() { Width = 7, Height = 7, RadiusX = 4, RadiusY = 4 };
        public readonly Ellipse Ping = new() { Width = 8, Height = 8, StrokeThickness = 2, Opacity = 0, IsHitTestVisible = false, RenderTransformOrigin = new Point(.5, .5) };
        public double X = double.NaN, Y, TargetX, TargetY, Alpha, TargetAlpha = 1;
        public NodeView(TopologyNode node)
        {
            Node = node; Button.SetResourceReference(Control.BackgroundProperty, "PanelSolidBrush"); Button.SetResourceReference(Control.BorderBrushProperty, "NodeStrokeBrush");
            Title.TextWrapping = Subtitle.TextWrapping = TextWrapping.NoWrap; Title.TextTrimming = Subtitle.TextTrimming = TextTrimming.CharacterEllipsis;
            Subtitle.Tabular(); Subtitle.SetResourceReference(TextBlock.ForegroundProperty, "TextTertiaryBrush");
            var canvas = new Canvas { Margin = new Thickness(-1) }; canvas.Children.Add(Ping); canvas.Children.Add(Marker); canvas.Children.Add(Title); canvas.Children.Add(Subtitle); Button.Content = canvas;
            TipTitle.LineHeight = TipSubtitle.LineHeight = 16; var tip = new ToolTip { Content = Ui.Column(TipTitle, TipSubtitle), MaxWidth = 280, Padding = new Thickness(8, 6, 8, 8), Placement = System.Windows.Controls.Primitives.PlacementMode.Bottom, VerticalOffset = 6 }; Button.ToolTip = tip; ToolTipService.SetInitialShowDelay(Button, 0); ToolTipService.SetBetweenShowDelay(Button, 0);
        }
    }
    private sealed class LinkSurface(ProxyTopologyControl owner) : FrameworkElement
    {
        // Lead is the straight run through the lane that a link leaving it starts with.
        private readonly record struct Route(Point Start, Point End, double Middle, double Lead)
        {
            public Point At(double t)
            {
                if (Lead > 0)
                {
                    var share = Lead / (Lead + (End.X - Start.X) * 1.1);
                    if (t < share) return new(Start.X - Lead * (1 - t / share), Start.Y);
                    t = (t - share) / (1 - share);
                }
                var u = 1 - t; double Mix(double a, double b, double c, double d) => u * u * u * a + 3 * u * u * t * b + 3 * u * t * t * c + t * t * t * d;
                return new(Mix(Start.X, Middle, Middle, End.X), Mix(Start.Y, Start.Y, End.Y, End.Y));
            }
        }
        private static double ArrowLength(double weight) => 7 + weight * 3;
        private Route? Curve(LinkView state)
        {
            var link = state.Link; Point start, end; double lead = 0;
            if (owner.lanes.TryGetValue(link.From, out var leaving)) { start = new(owner.columns[1] + owner.boxWidth, leaving); lead = owner.boxWidth; }
            else if (owner.views.TryGetValue(link.From, out var from) && !double.IsNaN(from.X)) start = new(Canvas.GetLeft(from.Button) + owner.boxWidth, Canvas.GetTop(from.Button) + owner.boxHeight / 2 + Offset(state.Out));
            else return null;
            // An arrowhead fills the last stretch in front of a box.
            if (owner.lanes.TryGetValue(link.To, out var joining)) end = new(owner.columns[1], joining);
            else if (owner.views.TryGetValue(link.To, out var to) && !double.IsNaN(to.X)) end = new(Canvas.GetLeft(to.Button) - ArrowLength(Weight(link.Rate)), Canvas.GetTop(to.Button) + owner.boxHeight / 2 + Offset(state.Into));
            else return null;
            return new(start, end, (start.X + end.X) / 2, lead);
        }
        private static double Offset(double value) => double.IsNaN(value) ? 0 : value;
        private Brush Resource(string key) => (Brush?)owner.TryFindResource(key) ?? Brushes.Gray;
        // The line colours stand for policy groups; a route without one stays neutral.
        private Brush BrushFor(TopologyLink link) => Resource(link.GroupColor is { } line ? "Line" + line + "Brush" : link.Kind == "reject" ? "DangerBrush" : link.Kind == "direct" ? "TextTertiaryBrush" : "TextSecondaryBrush");
        internal (string From, string To)? HitLink(Point point)
        {
            (string, string)? hit = null; var nearest = 36d;
            foreach (var (key, state) in owner.links)
            {
                if (state.Goal <= 0 || Curve(state) is not { } route || point.X < route.Start.X - route.Lead - 6 || point.X > route.End.X + 6) continue;
                var previous = route.At(0);
                for (var index = 1; index <= 24; index++)
                {
                    var next = route.At(index / 24d); var step = next - previous; var t = Math.Clamp((point - previous) * step / Math.Max(step.LengthSquared, 1e-6), 0, 1);
                    var distance = (point - (previous + step * t)).LengthSquared; if (distance < nearest) { nearest = distance; hit = key; }
                    previous = next;
                }
            }
            return hit;
        }
        protected override void OnRender(DrawingContext drawing)
        {
            base.OnRender(drawing); DrawLane(drawing);
            var panel = Resource("PanelSolidBrush");
            // The route being pointed at is drawn last, on top; otherwise the busiest is.
            foreach (var state in owner.links.Values.OrderBy(item => owner.focus is not null && owner.Related(item.Link)).ThenBy(item => item.Link.Rate))
            {
                var link = state.Link; if (Curve(state) is not { } curve) continue;
                var path = new StreamGeometry(); using (var writer = path.Open()) { writer.BeginFigure(curve.Start, false, false); writer.BezierTo(new Point(curve.Middle, curve.Start.Y), new Point(curve.Middle, curve.End.Y), curve.End, true, false); } path.Freeze();
                var weight = Weight(link.Rate); var related = owner.Related(link); var width = 1.4 + weight * 3; var brush = BrushFor(link);
                // A gap in the card's colour on both sides, so crossing links read as over and under.
                drawing.PushOpacity(state.Alpha * (related ? .9 : .3)); drawing.DrawGeometry(null, new Pen(panel, width + 3), path); drawing.Pop();
                var shown = state.Alpha * (related ? 1 : .12) * (.55 + weight * .4); drawing.PushOpacity(shown);
                var pen = new Pen(brush, width); if (link.Rate <= 0) pen.DashStyle = new DashStyle([3 / width, 4 / width], 0);
                if (curve.Lead > 0) drawing.DrawLine(pen, new Point(curve.Start.X - curve.Lead, curve.Start.Y), curve.Start);
                drawing.DrawGeometry(null, pen, path); drawing.Pop();
                if (owner.lanes.ContainsKey(link.To)) continue;
                var length = ArrowLength(weight); var half = 3.2 + weight * 1.8; var head = new StreamGeometry();
                using (var writer = head.Open()) { writer.BeginFigure(new Point(curve.End.X - .5, curve.End.Y - half), true, true); writer.LineTo(new Point(curve.End.X + length - 1, curve.End.Y), false, false); writer.LineTo(new Point(curve.End.X - .5, curve.End.Y + half), false, false); } head.Freeze();
                drawing.PushOpacity(Math.Min(1, shown * 1.25)); drawing.DrawGeometry(brush, null, head); drawing.Pop();
            }
            if (!owner.active || !owner.IsVisible || !ProxyVisuals.Animate) return;
            foreach (var particle in owner.particles)
            {
                var link = particle.Link.Link; if (Curve(particle.Link) is not { } curve) continue;
                var point = curve.At(particle.T); var alpha = particle.Link.Alpha * (owner.Related(link) ? 1 : .1) * Math.Sin(Math.PI * particle.T); var brush = BrushFor(link); var ratio = owner.narrow ? 2 : 2.6;
                drawing.PushOpacity(alpha * (owner.Dark ? .26 : .12)); drawing.DrawEllipse(brush, null, point, particle.Radius * ratio, particle.Radius * ratio); drawing.Pop();
                drawing.PushOpacity(alpha); drawing.DrawEllipse(brush, null, point, particle.Radius, particle.Radius); drawing.Pop();
            }
        }
        // Open at both ends, so that it reads as a way through and not as one more box that links could end at.
        private void DrawLane(DrawingContext drawing)
        {
            if (double.IsNaN(owner.laneTop)) return;
            var left = owner.columns[1]; var right = left + owner.boxWidth; var top = owner.laneTop + .5; var bottom = owner.laneBottom + .5;
            drawing.DrawRectangle(Resource("SubtleHoverBrush"), null, new Rect(left, top, owner.boxWidth, bottom - top));
            var edge = new Pen(Resource("NodeStrokeBrush"), 1) { DashStyle = new DashStyle([3, 3], 0) };
            drawing.DrawLine(edge, new Point(left, top), new Point(right, top)); drawing.DrawLine(edge, new Point(left, bottom), new Point(right, bottom));
            var caption = new FormattedText(L.T("直达出口"), System.Globalization.CultureInfo.CurrentUICulture, FlowDirection.LeftToRight, new Typeface(owner.headings[0].FontFamily, FontStyles.Normal, FontWeights.Normal, FontStretches.Normal), owner.narrow ? 10 : 11, Resource("TextSecondaryBrush"), VisualTreeHelper.GetDpi(this).PixelsPerDip)
            { MaxTextWidth = Math.Max(1, owner.boxWidth - 16), MaxLineCount = 1, Trimming = TextTrimming.CharacterEllipsis };
            drawing.DrawText(caption, new Point(left + (owner.narrow ? 6 : 10), top + 3));
        }
    }
}
