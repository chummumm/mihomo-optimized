using System.Text.Json;

namespace Mihomo.Desktop.Services;

/// <summary>What the saved configuration asks for, not whether the device is ready.</summary>
internal sealed record TunDeviceState
{
    public bool Available { get; init; }
    /// <summary>Null or empty leaves the name to the core.</summary>
    public string? ConfiguredName { get; init; }
    /// <summary>TUN settings switched off in the file that the desktop switch turns on regardless.</summary>
    public string IgnoredFields { get; init; } = "";
    public string ConfigRevision { get; init; } = "";

    public static TunDeviceState Read(JsonElement status)
    {
        var device = Get(status, "tunDevice");
        var configured = Get(device, "configuredName");
        var ignored = Get(device, "ignoredFields");
        string revision = Get(device, "configRevision") is { ValueKind: JsonValueKind.String } item ? item.GetString() ?? "" : "";
        if (configured.ValueKind is not (JsonValueKind.String or JsonValueKind.Null) || string.IsNullOrWhiteSpace(revision)
            || ignored.ValueKind != JsonValueKind.Array || ignored.EnumerateArray().Any(field => field.ValueKind != JsonValueKind.String))
            return new TunDeviceState();
        return new TunDeviceState
        {
            Available = true,
            ConfiguredName = configured.GetString(),
            IgnoredFields = string.Join(", ", ignored.EnumerateArray().Select(field => field.GetString())),
            ConfigRevision = revision
        };
    }

    private static JsonElement Get(JsonElement value, string key) => value.ValueKind == JsonValueKind.Object
        && value.TryGetProperty(key, out var item) ? item : default;
}
