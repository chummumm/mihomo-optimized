using System.Net.Http;
using System.Text.Json;
using System.Windows;
using System.Windows.Controls;
using System.Windows.Input;
using System.Windows.Data;
using System.Windows.Documents;
using System.Windows.Media;
using Mihomo.Desktop.Controls;
using Mihomo.Desktop.Services;

namespace Mihomo.Desktop.Pages;

public sealed class RulesPage : NativePage
{
    private readonly DataGrid table = Ui.Table(("顺序", nameof(RuleRow.Index), 78), ("类型", nameof(RuleRow.Type), 180), ("内容", nameof(RuleRow.DisplayPayload), -2), ("策略", nameof(RuleRow.Proxy), 242));
    private readonly TextBox search = Ui.SearchBox("搜索规则", "RuleSearch", "search", true);
    private readonly StackPanel providers = new();
    private readonly TextBlock count = Ui.Muted("");
    private readonly TextBlock empty = Ui.Hint("没有符合筛选条件的规则。", 14);
    private readonly TextBlock providerCount = Ui.Muted("");
    private readonly ProxyExpander providerSection;
    private readonly Dictionary<string, string> policyColors = new(StringComparer.Ordinal);
    private List<RuleRow> rows = [];
    private JsonElement providerData;
    private readonly HashSet<string> updating = new(StringComparer.Ordinal);
    private bool showProviders;

    public RulesPage(AppSession session) : base(session, "rules", "规则", "")
    {
        count.FontSize = 13; count.LineHeight = 18.59; count.LineStackingStrategy = LineStackingStrategy.BlockLineHeight;
        var layout = new Grid(); layout.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto }); layout.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto }); layout.RowDefinitions.Add(new RowDefinition());
        layout.Children.Add(new ListToolbar(search, count));
        search.TextChanged += (_, _) => ApplyFilter(); search.KeyDown += (_, e) => { if (e.Key == Key.Escape) { search.Clear(); e.Handled = true; } };
        providerSection = SettingsExpander.Create("RuleProviders", "document-text", "规则集", "", new ScrollViewer { Content = providers, MaxHeight = 264, VerticalScrollBarVisibility = ScrollBarVisibility.Auto, Padding = new Thickness(0) }, descriptionBlock: providerCount);
        providerSection.Visibility = Visibility.Collapsed; providerSection.Margin = new Thickness(0, 0, 0, 16); Grid.SetRow(providerSection, 1); layout.Children.Add(providerSection);
        var surface = new Grid(); surface.SizeChanged += (_, _) => surface.Clip = new RectangleGeometry(new Rect(surface.RenderSize), 3, 3); table.BorderThickness = new Thickness(0); surface.Children.Add(table); table.Id("RuleTable"); table.RowHeight = 40;
        table.RowStyle = RuleVisuals.Style("Row"); table.CanUserResizeColumns = table.CanUserSortColumns = table.CanUserReorderColumns = false;
        foreach (var column in table.Columns) column.MinWidth = 0;
        table.Columns[0].Header = "#";
        var indexStyle = new Style(typeof(TextBlock)); indexStyle.Setters.Add(new Setter(TextBlock.FontSizeProperty, 12d)); indexStyle.Setters.Add(new Setter(TextBlock.ForegroundProperty, new DynamicResourceExtension("TextTertiaryBrush")));
        ((DataGridTextColumn)table.Columns[0]).ElementStyle = indexStyle;
        var payloadStyle = new Style(typeof(TextBlock)); payloadStyle.Setters.Add(new Setter(TextBlock.FontSizeProperty, 14d)); payloadStyle.Setters.Add(new Setter(TextBlock.TextTrimmingProperty, TextTrimming.CharacterEllipsis)); payloadStyle.Setters.Add(new Setter(FrameworkElement.ToolTipProperty, new Binding(nameof(RuleRow.Payload))));
        ((DataGridTextColumn)table.Columns[2]).ElementStyle = payloadStyle;
        var label = new FrameworkElementFactory(typeof(TextBlock)); label.SetBinding(TextBlock.TextProperty, new Binding(nameof(RuleRow.Type))); label.SetValue(TextBlock.FontSizeProperty, 13d); label.SetValue(TextBlock.TextTrimmingProperty, TextTrimming.CharacterEllipsis); label.SetResourceReference(TextBlock.ForegroundProperty, "TextSecondaryBrush");
        var typeColumn = new DataGridTemplateColumn { CellTemplate = new DataTemplate { VisualTree = label }, Width = 180 };
        L.Bind(typeColumn, DataGridColumn.HeaderProperty, "类型"); table.Columns[1] = typeColumn;
        var route = new FrameworkElementFactory(typeof(RulePolicyLabel)); route.SetBinding(RulePolicyLabel.LabelProperty, new Binding(nameof(RuleRow.Proxy))); route.SetBinding(RulePolicyLabel.BrushKeyProperty, new Binding(nameof(RuleRow.BrushKey))); route.SetBinding(FrameworkElement.ToolTipProperty, new Binding(nameof(RuleRow.Proxy)));
        var routeColumn = new DataGridTemplateColumn { CellTemplate = new DataTemplate { VisualTree = route }, Width = 242, MinWidth = 0 };
        L.Bind(routeColumn, DataGridColumn.HeaderProperty, "策略"); table.Columns[3] = routeColumn;
        empty.HorizontalAlignment = HorizontalAlignment.Center; empty.VerticalAlignment = VerticalAlignment.Top; empty.Margin = new Thickness(0, 58, 0, 0); empty.Visibility = Visibility.Collapsed; surface.Children.Add(empty);
        var frame = Ui.Card(surface, 0); frame.Margin = new Thickness(0); frame.CornerRadius = new CornerRadius(4); frame.MinHeight = 240; frame.ClipToBounds = true; frame.SetResourceReference(Border.BackgroundProperty, "SolidCardBrush"); Grid.SetRow(frame, 2); layout.Children.Add(frame); SetBody(layout);
        SizeChanged += (_, _) => UpdateMetrics(); Body.SizeChanged += (_, _) => UpdateMetrics(); UpdateMetrics();
    }

    private void UpdateMetrics()
    {
        bool narrow = PageContainerWidth <= 640;
        double inset = narrow ? 12 : 16, gap = narrow ? 8 : 12;
        table.Columns[0].Width = inset + (narrow ? 36 : 56) + gap / 2;
        table.Columns[1].Width = (narrow ? 112 : 168) + gap;
        table.Columns[3].Width = gap / 2 + (narrow ? 96 : 220) + inset;
        for (int index = 0; index < table.Columns.Count; index++)
        {
            var padding = new Thickness(index == 0 ? inset : gap / 2, 0, index == table.Columns.Count - 1 ? inset : gap / 2, 0);
            var header = new Style(typeof(System.Windows.Controls.Primitives.DataGridColumnHeader), RuleVisuals.Style("Header")); header.Setters.Add(new Setter(Control.PaddingProperty, padding));
            if (index == 0) header.Setters.Add(new Setter(Control.ForegroundProperty, new DynamicResourceExtension("TextTertiaryBrush")));
            table.Columns[index].HeaderStyle = header;
            var cell = new Style(typeof(DataGridCell), RuleVisuals.Style("Cell")); cell.Setters.Add(new Setter(Control.PaddingProperty, padding)); table.Columns[index].CellStyle = cell;
        }
    }

    public override async Task RefreshAsync()
    {
        if (!IsRunning) { Message(InactiveMessage); return; }
        var controller = ControllerIdentity;
        var rulesTask = Get("rules"); var providerTask = Get("providers/rules"); var proxiesTask = Get("proxies"); var versionTask = Get("version"); await Task.WhenAll(rulesTask, providerTask, proxiesTask, versionTask);
        if (!IsActive || !IsRunning || controller != ControllerIdentity) return;
        var proxyData = (await proxiesTask).Get("proxies"); policyColors.Clear();
        foreach (var name in proxyData.Get("GLOBAL").Get("all").Items().Select(item => item.Text()).Where(name => name != "GLOBAL" && proxyData.Get(name).Get("all").ValueKind == JsonValueKind.Array))
            policyColors.TryAdd(name, "Line" + policyColors.Count % 9 + "Brush");
        rows = (await rulesTask).Get("rules").Items().Select((item, index) => new RuleRow(index + 1, item.Text("type"), item.Text("payload"), item.Text("proxy"), PolicyBrush(item.Text("proxy")))).ToList(); ApplyFilter();
        // Keep the real provider model available, while following the reference
        // UI's /version.premium capability gate for the visible section.
        showProviders = (await versionTask).Bool("premium");
        providerData = (await providerTask).Get("providers"); RenderProviders(); Message("");
    }
    private void RenderProviders()
    {
        providers.Children.Clear(); double total = 0;
        foreach (var provider in providerData.Fields())
        {
            var name = provider.Name; var value = provider.Value; var busy = updating.Contains(name); var amount = value.Number("ruleCount"); total += amount;
            var update = Action("更新", "UpdateRuleProvider_" + name, () => UpdateProvider(name)); update.Margin = new Thickness(0); update.IsEnabled = !busy && IsRunning;
            var icon = new FluentIcon("update", 16) { Margin = new Thickness(0, 0, 8, 0), VerticalAlignment = VerticalAlignment.Center }; ProxyVisuals.SetBusyIcon(icon, busy);
            var content = new StackPanel { Orientation = Orientation.Horizontal }; content.Children.Add(icon); content.Children.Add(Ui.Label("更新")); update.Content = content;
            var details = new List<string> { value.Text("vehicleType"), value.Text("behavior"), L.F("{0} 条规则", amount.ToString("N0", System.Globalization.CultureInfo.CurrentCulture)) };
            if (DateTimeOffset.TryParse(value.Text("updatedAt"), out var updatedAt)) details.Add(L.F("{0}更新", ConnectionVisuals.RelativeTime(updatedAt)));
            var title = Ui.Text(name); title.TextWrapping = TextWrapping.NoWrap; title.TextTrimming = TextTrimming.CharacterEllipsis; title.ToolTip = name;
            var row = new Grid(); row.ColumnDefinitions.Add(new ColumnDefinition()); row.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
            row.Children.Add(SettingsCard.Copy(title, Ui.Muted(string.Join(" · ", details.Where(part => part.Length > 0))))); update.VerticalAlignment = VerticalAlignment.Center; Grid.SetColumn(update, 1); row.Children.Add(update);
            var line = new Border { Child = row, Padding = new Thickness(16 + SettingsCard.IconColumn, 10, 16, 10), BorderThickness = new Thickness(0, providers.Children.Count == 0 ? 0 : 1, 0, 0) }; line.SetResourceReference(Border.BorderBrushProperty, "DividerBrush"); providers.Children.Add(line);
        }
        providerSection.Visibility = showProviders && providers.Children.Count > 0 ? Visibility.Visible : Visibility.Collapsed;
        providerCount.Text = L.F("{0} 个规则集，共 {1} 条规则", providers.Children.Count, total.ToString("N0", System.Globalization.CultureInfo.CurrentCulture));
    }
    private string PolicyBrush(string name) => name switch { "GLOBAL" => "LineSystemBrush", "DIRECT" => "TextTertiaryBrush", "REJECT" or "REJECT-DROP" => "DangerBrush", _ => policyColors.GetValueOrDefault(name, "TextTertiaryBrush") };
    private async Task UpdateProvider(string name)
    {
        if (!IsRunning || !updating.Add(name)) return; var controller = ControllerIdentity; RenderProviders();
        try { await Session.ApiAsync(HttpMethod.Put, "providers/rules/" + Uri.EscapeDataString(name), cancellationToken: PageToken); if (IsActive && IsRunning && controller == ControllerIdentity) await RefreshAsync(); }
        finally { updating.Remove(name); RenderProviders(); }
    }
    public override async Task NavigateToAsync(NavigationTarget target)
    {
        if (target.Query is null) return;
        search.Text = target.Query;
        if (rows.Count == 0 && IsRunning) await RunAsync(RefreshAsync);
    }
    protected override void OnLanguageChanged() { ApplyFilter(); RenderProviders(); base.OnLanguageChanged(); }
    protected override void OnStatusChanged() { if (!IsRunning) { rows.Clear(); providerData = default; showProviders = false; table.ItemsSource = null; providers.Children.Clear(); count.Text = ""; empty.Visibility = Visibility.Collapsed; providerSection.Visibility = Visibility.Collapsed; Message(InactiveMessage); } }
    private void ApplyFilter()
    {
        var term = search.Text.Trim(); var selected = rows.Where(row => (row.Type + " " + row.Payload + " " + row.Proxy).Contains(term, StringComparison.CurrentCultureIgnoreCase)).ToArray();
        table.ItemsSource = selected; count.Inlines.Clear(); var number = new Run(term.Length > 0 ? $"{selected.Length} / {rows.Count}" : rows.Count.ToString(System.Globalization.CultureInfo.InvariantCulture)); number.SetResourceReference(TextElement.ForegroundProperty, "TextPrimaryBrush"); count.Inlines.Add(number); count.Inlines.Add(new Run(" " + L.T("条规则")));
        empty.Visibility = term.Length > 0 && selected.Length == 0 && IsRunning ? Visibility.Visible : Visibility.Collapsed;
    }
    public sealed record RuleRow(int Index, string Type, string Payload, string Proxy, string BrushKey) { public string DisplayPayload => Payload.Length > 0 ? Payload : "*"; }
}
