using System.Globalization;
using System.Runtime.CompilerServices;
using System.Windows;
using System.Windows.Automation;
using System.Windows.Controls;
using System.Windows.Input;
using System.Windows.Markup;
using System.Windows.Media;
using System.Windows.Media.Animation;

namespace Mihomo.Desktop.Controls;

/// <summary>The rule list keeps the reference's fixed column insets and has no sortable header state.</summary>
internal static class RuleVisuals
{
    private static readonly ResourceDictionary templates = (ResourceDictionary)XamlReader.Parse("""
      <ResourceDictionary xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation" xmlns:x="http://schemas.microsoft.com/winfx/2006/xaml">
        <Style x:Key="Header" TargetType="DataGridColumnHeader">
          <Setter Property="Height" Value="34"/><Setter Property="FontSize" Value="12"/><Setter Property="FontWeight" Value="Normal"/>
          <Setter Property="Foreground" Value="{DynamicResource TextSecondaryBrush}"/><Setter Property="Background" Value="{DynamicResource SolidCardBrush}"/>
          <Setter Property="Template"><Setter.Value><ControlTemplate TargetType="DataGridColumnHeader"><Border Background="{TemplateBinding Background}" BorderBrush="{DynamicResource DividerBrush}" BorderThickness="0,0,0,1" Padding="{TemplateBinding Padding}"><TextBlock Text="{TemplateBinding Content}" FontSize="{TemplateBinding FontSize}" FontWeight="{TemplateBinding FontWeight}" Foreground="{TemplateBinding Foreground}" HorizontalAlignment="Left" VerticalAlignment="Center" TextWrapping="NoWrap" TextTrimming="CharacterEllipsis"/></Border></ControlTemplate></Setter.Value></Setter>
        </Style>
        <Style x:Key="Cell" TargetType="DataGridCell">
          <Setter Property="BorderThickness" Value="0"/><Setter Property="Foreground" Value="{DynamicResource TextPrimaryBrush}"/><Setter Property="FocusVisualStyle" Value="{x:Null}"/><Setter Property="Background" Value="Transparent"/>
          <Setter Property="Template"><Setter.Value><ControlTemplate TargetType="DataGridCell"><Border Padding="{TemplateBinding Padding}" Background="Transparent"><ContentPresenter VerticalAlignment="Center" HorizontalAlignment="Stretch"/></Border></ControlTemplate></Setter.Value></Setter>
        </Style>
        <Style x:Key="Row" TargetType="DataGridRow"><Setter Property="Background" Value="Transparent"/><Setter Property="BorderBrush" Value="{DynamicResource DividerBrush}"/><Setter Property="BorderThickness" Value="0,0,0,1"/><Setter Property="FocusVisualStyle" Value="{x:Null}"/></Style>
      </ResourceDictionary>
      """);
    static RuleVisuals() => ((Style)templates["Row"]).Setters.Add(new EventSetter(FrameworkElement.LoadedEvent, new RoutedEventHandler((sender, _) => RowState.Attach((DataGridRow)sender))));
    internal static Style Style(string key) => (Style)templates[key];
    private sealed class RowState
    {
        private static readonly ConditionalWeakTable<DataGridRow, RowState> states = new();
        private readonly DataGridRow row;
        private bool subscribed;
        private RowState(DataGridRow row) { this.row = row; row.MouseEnter += Pointer; row.MouseLeave += Pointer; row.Unloaded += (_, _) => { if (subscribed) DesignTokens.Changed -= Theme; subscribed = false; }; }
        internal static void Attach(DataGridRow row) { var state = states.GetValue(row, value => new RowState(value)); if (!state.subscribed) { state.subscribed = true; DesignTokens.Changed += state.Theme; } state.Paint(false); }
        private void Pointer(object sender, MouseEventArgs e) => Paint(true);
        private void Theme() => Paint(false);
        private void Paint(bool animate)
        {
            var next = row.IsMouseOver && row.TryFindResource("SubtleHoverBrush") is SolidColorBrush fill ? fill.Color : Colors.Transparent;
            var previous = (row.Background as SolidColorBrush)?.Color ?? Colors.Transparent; if (previous == next) return;
            var brush = new SolidColorBrush(next); row.Background = brush;
            if (animate && ProxyVisuals.Animate) brush.BeginAnimation(SolidColorBrush.ColorProperty, new ColorAnimation(previous, next, TimeSpan.FromMilliseconds(83)));
        }
    }
}

/// <summary>One mark per meaning on every page: a policy group is a square in its line colour, a node or an exit is a dot.</summary>
internal static class PolicyMark
{
    internal static bool IsGroup(string brushKey) => brushKey.StartsWith("Line", StringComparison.Ordinal) && brushKey != "LineSystemBrush";
    internal static void Draw(DrawingContext drawing, Brush brush, Point centre, bool group)
    {
        if (group) drawing.DrawRoundedRectangle(brush, null, new Rect(centre.X - 4, centre.Y - 4, 8, 8), 2, 2);
        else drawing.DrawEllipse(brush, null, centre, 3.5, 3.5);
    }
}

public sealed class RulePolicyLabel : Control
{
    public static readonly DependencyProperty LabelProperty = DependencyProperty.Register(nameof(Label), typeof(string), typeof(RulePolicyLabel), new FrameworkPropertyMetadata("", FrameworkPropertyMetadataOptions.AffectsRender, (target, args) => AutomationProperties.SetName(target, (string)args.NewValue)));
    public static readonly DependencyProperty BrushKeyProperty = DependencyProperty.Register(nameof(BrushKey), typeof(string), typeof(RulePolicyLabel), new FrameworkPropertyMetadata("TextTertiaryBrush", FrameworkPropertyMetadataOptions.AffectsRender));
    public string Label { get => (string)GetValue(LabelProperty); set => SetValue(LabelProperty, value); }
    public string BrushKey { get => (string)GetValue(BrushKeyProperty); set => SetValue(BrushKeyProperty, value); }
    public RulePolicyLabel() { Height = 39; ClipToBounds = true; SetResourceReference(FontFamilyProperty, "BodyFont"); SetResourceReference(ForegroundProperty, "TextPrimaryBrush"); Loaded += (_, _) => DesignTokens.Changed += Refresh; Unloaded += (_, _) => DesignTokens.Changed -= Refresh; }
    private void Refresh() => InvalidateVisual();
    protected override void OnRender(DrawingContext drawing)
    {
        if (ActualWidth <= 18) return;
        PolicyMark.Draw(drawing, TryFindResource(BrushKey) as Brush ?? Foreground, new Point(5, ActualHeight / 2), PolicyMark.IsGroup(BrushKey));
        var text = new FormattedText(Label, CultureInfo.CurrentUICulture, FlowDirection.LeftToRight, new Typeface(FontFamily, FontStyles.Normal, FontWeights.Normal, FontStretches.Normal), 14, Foreground, VisualTreeHelper.GetDpi(this).PixelsPerDip)
        { MaxTextWidth = Math.Max(1, ActualWidth - 18), MaxLineCount = 1, Trimming = TextTrimming.CharacterEllipsis };
        drawing.DrawText(text, new Point(18, (ActualHeight - text.Height) / 2));
    }
}
