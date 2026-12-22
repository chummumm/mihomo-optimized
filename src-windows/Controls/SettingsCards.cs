using System.Windows;
using System.Windows.Automation;
using System.Windows.Automation.Peers;
using System.Windows.Controls;
using System.Windows.Media;
using Mihomo.Desktop.Services;

namespace Mihomo.Desktop.Controls;

/// <summary>
/// The Windows 11 Settings row, used on every page: a bare 20px icon, title and description on the
/// left, one control or a reading on the right, and an optional part below a divider.
/// </summary>
internal class SettingsCard : Grid
{
    /// <summary>Settings leaves 4px between the rows of one group.</summary>
    internal const double Gap = 4;
    internal const double IconColumn = 36;
    private const double CompactWidth = 520;
    private readonly SettingsAttention attention = new();
    private readonly Grid? row;
    private readonly FrameworkElement? copy, control;
    private readonly Border? footer;
    private bool? compact;
    internal FluentIcon? Icon { get; }
    internal TextBlock? Title { get; }
    internal TextBlock? Description { get; }

    /// <summary>The same frame around free-form content.</summary>
    internal SettingsCard(UIElement content)
    {
        var surface = new Border { Child = content, CornerRadius = new CornerRadius(4), BorderThickness = new Thickness(1) };
        surface.SetResourceReference(Border.BackgroundProperty, "SurfaceBrush");
        surface.SetResourceReference(Border.BorderBrushProperty, "CardStrokeBrush");
        Children.Add(surface); Children.Add(attention); Focusable = true;
        Margin = new Thickness(0, 0, 0, Gap);
    }

    internal SettingsCard(string icon, string title, string description = "", FrameworkElement? control = null,
        FrameworkElement? footer = null, TextBlock? descriptionBlock = null, TextBlock? titleBlock = null)
        : this(new StackPanel())
    {
        this.control = control;
        row = new Grid { VerticalAlignment = VerticalAlignment.Center };
        row.ColumnDefinitions.Add(new ColumnDefinition { Width = new GridLength(IconColumn) });
        row.ColumnDefinitions.Add(new ColumnDefinition()); row.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
        row.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto }); row.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        Icon = new FluentIcon(icon, 20) { HorizontalAlignment = HorizontalAlignment.Left, VerticalAlignment = VerticalAlignment.Center };
        row.Children.Add(Icon);
        Title = titleBlock ?? Ui.Label(title, 14); Description = descriptionBlock ?? Ui.Hint(description);
        copy = Copy(Title, Description);
        if (descriptionBlock is null && description.Length == 0) Description.Visibility = Visibility.Collapsed;
        Grid.SetColumn(copy, 1); row.Children.Add(copy);
        if (control is not null) { control.VerticalAlignment = VerticalAlignment.Center; row.Children.Add(control); }
        var rows = (StackPanel)((Border)Children[0]).Child;
        rows.Children.Add(new Border { Child = row, Padding = new Thickness(16, 12, 16, 12), MinHeight = 66 });
        if (footer is not null)
        {
            this.footer = Foot(footer); rows.Children.Add(this.footer);
        }
        if (title.Length > 0) L.Bind(this, AutomationProperties.NameProperty, title);
        SizeChanged += (_, args) => { if (args.WidthChanged) Adapt(ActualWidth <= CompactWidth); };
        Adapt(false);
    }

    private void Adapt(bool narrow)
    {
        if (compact == narrow || row is null || copy is null) return;
        compact = narrow;
        Grid.SetColumnSpan(copy, narrow || control is null ? 2 : 1);
        if (control is not null)
        {
            Grid.SetRow(control, narrow ? 1 : 0); Grid.SetColumn(control, narrow ? 1 : 2); Grid.SetColumnSpan(control, narrow ? 2 : 1);
            control.HorizontalAlignment = narrow ? HorizontalAlignment.Left : HorizontalAlignment.Right;
            control.Margin = narrow ? new Thickness(0, 8, 0, 0) : new Thickness(16, 0, 0, 0);
        }
        if (footer is not null) footer.Padding = new Thickness(narrow ? 16 : 16 + IconColumn, 12, 16, 16);
    }

    internal void Flash() => attention.Start();
    internal void ClearAttention() => attention.Stop();
    protected override AutomationPeer OnCreateAutomationPeer() => new CardPeer(this);
    private sealed class CardPeer(SettingsCard owner) : FrameworkElementAutomationPeer(owner)
    {
        protected override AutomationControlType GetAutomationControlTypeCore() => AutomationControlType.Group;
        protected override string GetClassNameCore() => "SettingCard";
    }

    /// <summary>Title over description with the line heights Settings uses.</summary>
    internal static StackPanel Copy(TextBlock title, TextBlock description)
    {
        title.LineHeight = 20; description.LineHeight = 16; description.Margin = new Thickness(0);
        title.LineStackingStrategy = description.LineStackingStrategy = LineStackingStrategy.BlockLineHeight;
        var text = Ui.Column(title, description); text.VerticalAlignment = VerticalAlignment.Center; return text;
    }
    internal static Border Foot(UIElement content)
    {
        var foot = new Border { Child = content, BorderThickness = new Thickness(0, 1, 0, 0), Padding = new Thickness(16 + IconColumn, 12, 16, 16), CornerRadius = new CornerRadius(0, 0, 3, 3) };
        foot.SetResourceReference(Border.BorderBrushProperty, "DividerBrush"); foot.SetResourceReference(Border.BackgroundProperty, "CardSecondaryBrush"); return foot;
    }
    /// <summary>A line inside an expanded card: its label on the left, a reading or control on the right.</summary>
    internal static Border Item(string label, FrameworkElement value, bool first = false)
    {
        var line = new Grid { MinHeight = 24 }; line.ColumnDefinitions.Add(new ColumnDefinition()); line.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
        line.Children.Add(Ui.Label(label)); value.VerticalAlignment = VerticalAlignment.Center; value.Margin = new Thickness(16, 0, 0, 0); Grid.SetColumn(value, 1); line.Children.Add(value);
        var frame = new Border { Child = line, Padding = new Thickness(16 + IconColumn, 12, 16, 12), BorderThickness = new Thickness(0, first ? 0 : 1, 0, 0) };
        frame.SetResourceReference(Border.BorderBrushProperty, "DividerBrush"); return frame;
    }
    /// <summary>The switch with "On"/"Off" beside it.</summary>
    internal static FrameworkElement Switch(System.Windows.Controls.Primitives.ToggleButton toggle)
    {
        var state = Ui.Text("", 14); state.MinWidth = 14; state.TextAlignment = TextAlignment.Right; state.Margin = new Thickness(0, 0, 12, 0);
        void Update() => state.Text = L.T(toggle.IsChecked == true ? "开" : "关");
        toggle.Checked += (_, _) => Update(); toggle.Unchecked += (_, _) => Update(); state.Loaded += (_, _) => { L.Changed += Update; Update(); }; state.Unloaded += (_, _) => L.Changed -= Update;
        var layout = new StackPanel { Orientation = Orientation.Horizontal, VerticalAlignment = VerticalAlignment.Center };
        toggle.VerticalAlignment = VerticalAlignment.Center; layout.Children.Add(state); layout.Children.Add(toggle); Update(); return layout;
    }
}

/// <summary>A Settings row that opens in place.</summary>
internal static class SettingsExpander
{
    internal static ProxyExpander Create(string id, string icon, string title, string description, UIElement body,
        FrameworkElement? reading = null, TextBlock? descriptionBlock = null)
    {
        var expander = new ProxyExpander { CornerRadius = new CornerRadius(4), Margin = new Thickness(0, 0, 0, SettingsCard.Gap) }.Id(id);
        var row = new Grid(); row.ColumnDefinitions.Add(new ColumnDefinition { Width = new GridLength(SettingsCard.IconColumn) });
        row.ColumnDefinitions.Add(new ColumnDefinition()); row.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto }); row.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
        row.Children.Add(new FluentIcon(icon, 20) { HorizontalAlignment = HorizontalAlignment.Left, VerticalAlignment = VerticalAlignment.Center });
        var hint = descriptionBlock ?? Ui.Hint(description); var copy = SettingsCard.Copy(Ui.Label(title, 14), hint); Grid.SetColumn(copy, 1); row.Children.Add(copy);
        if (reading is not null) { reading.VerticalAlignment = VerticalAlignment.Center; reading.Margin = new Thickness(16, 0, 0, 0); Grid.SetColumn(reading, 2); row.Children.Add(reading); }
        var caret = new FluentIcon("chevron-down", 12) { Margin = new Thickness(18, 0, 6, 0), VerticalAlignment = VerticalAlignment.Center }; Grid.SetColumn(caret, 3); row.Children.Add(caret);
        expander.SetCaret(caret);
        expander.Header = new Border { Child = row, Padding = new Thickness(16, 12, 16, 12), MinHeight = 66 };
        var foot = new Border { Child = body, BorderThickness = new Thickness(0, 1, 0, 0), CornerRadius = new CornerRadius(0, 0, 3, 3) };
        foot.SetResourceReference(Border.BorderBrushProperty, "DividerBrush"); foot.SetResourceReference(Border.BackgroundProperty, "CardSecondaryBrush");
        expander.Content = foot; L.Bind(expander, AutomationProperties.NameProperty, title);
        return expander;
    }
}

/// <summary>The heading above a group of rows.</summary>
internal static class SettingsGroup
{
    internal static DockPanel Header(string title, FrameworkElement? aside = null, FrameworkElement? count = null, bool first = false)
    {
        var heading = new DockPanel { Margin = new Thickness(1, first ? 0 : 28, 0, 8), LastChildFill = false };
        var label = Ui.Label(title, 14, true); label.LineHeight = 20; label.LineStackingStrategy = LineStackingStrategy.BlockLineHeight; label.VerticalAlignment = VerticalAlignment.Center;
        heading.Children.Add(label);
        if (count is not null) { count.Margin = new Thickness(8, 0, 0, 0); count.VerticalAlignment = VerticalAlignment.Center; heading.Children.Add(count); }
        if (aside is not null) { DockPanel.SetDock(aside, Dock.Right); aside.VerticalAlignment = VerticalAlignment.Center; heading.Children.Insert(0, aside); }
        return heading;
    }
}

/// <summary>
/// The line above a list, as on "Installed apps": search on the left, filters and commands on the
/// right. The two halves stack when they no longer fit.
/// </summary>
internal sealed class ListToolbar : Panel
{
    private const double SearchWidth = 320, Space = 16, RowSpace = 8;
    private readonly FrameworkElement? search;
    private readonly WrapPanel commands = new();
    private bool stacked;
    internal ListToolbar(FrameworkElement? search, params FrameworkElement[] items)
    {
        this.search = search; Margin = new Thickness(0, 0, 0, 16);
        if (search is not null) { search.Margin = new Thickness(0); search.MinWidth = 0; search.Width = double.NaN; search.HorizontalAlignment = HorizontalAlignment.Stretch; Children.Add(search); }
        for (int index = 0; index < items.Length; index++) { items[index].Margin = new Thickness(index == 0 ? 0 : 8, 0, 0, 0); items[index].VerticalAlignment = VerticalAlignment.Center; commands.Children.Add(items[index]); }
        Children.Add(commands);
    }
    protected override Size MeasureOverride(Size available)
    {
        double width = double.IsFinite(available.Width) ? available.Width : 1000;
        commands.Measure(new Size(double.PositiveInfinity, double.PositiveInfinity));
        if (search is null) { commands.Measure(new Size(width, double.PositiveInfinity)); return new Size(width, commands.DesiredSize.Height); }
        stacked = 220 + Space + commands.DesiredSize.Width > width;
        if (stacked) commands.Measure(new Size(width, double.PositiveInfinity));
        search.Measure(new Size(stacked ? width : Math.Min(SearchWidth, width - Space - commands.DesiredSize.Width), double.PositiveInfinity));
        return new Size(width, stacked ? search.DesiredSize.Height + (commands.DesiredSize.Height > 0 ? RowSpace + commands.DesiredSize.Height : 0) : Math.Max(search.DesiredSize.Height, commands.DesiredSize.Height));
    }
    protected override Size ArrangeOverride(Size final)
    {
        if (search is null) { commands.Arrange(new Rect(0, 0, final.Width, final.Height)); return final; }
        if (stacked)
        {
            search.Arrange(new Rect(0, 0, final.Width, search.DesiredSize.Height));
            commands.Arrange(new Rect(0, search.DesiredSize.Height + RowSpace, final.Width, commands.DesiredSize.Height)); return final;
        }
        double width = commands.DesiredSize.Width;
        search.Arrange(new Rect(0, (final.Height - search.DesiredSize.Height) / 2, Math.Min(SearchWidth, Math.Max(0, final.Width - Space - width)), search.DesiredSize.Height));
        commands.Arrange(new Rect(Math.Max(0, final.Width - width), (final.Height - commands.DesiredSize.Height) / 2, width, commands.DesiredSize.Height));
        return final;
    }
}
