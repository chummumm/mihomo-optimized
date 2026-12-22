using System.Text.Json;
using Mihomo.Desktop.Services;

internal static class TunDeviceStateTests
{
    public static void Run()
    {
        ReadsTheConfiguredNameAsItIs();
        RejectsIncompleteMetadata();
        KeepsTheConfigurationRevisionBound();
        Console.WriteLine("TUN device status: configured name, replaced settings and ordered source revisions passed.");
    }

    private static void ReadsTheConfiguredNameAsItIs()
    {
        var state = Read(Snapshot());
        Check(state.Available && state.ConfiguredName == "utun" && state.IgnoredFields.Length == 0 && state.ConfigRevision == "revision-a",
            "Reading the configured name changed it");
        foreach (string? defaultName in new[] { null, "" })
        {
            var defaults = Read(Snapshot(device: values => values["configuredName"] = defaultName));
            Check(defaults.Available && defaults.ConfiguredName == defaultName, "An implicit core name was rejected or replaced by an invented one");
        }
        Check(Read(Snapshot(device: values => values["ignoredFields"] = new[] { "auto-route", "auto-detect-interface" })).IgnoredFields
            == "auto-route, auto-detect-interface", "Replaced settings were lost");
        Check(Read(Snapshot(device: values => { values["managed"] = true; values["effectiveName"] = "MihomoDesktop"; })) == state,
            "A name mapping of an older host was shown as the current one");
        Check(!DesktopRuntimeState.Read(Snapshot()).RuntimeAvailable, "A configured name was treated as evidence that the core was ready");
    }

    private static void RejectsIncompleteMetadata()
    {
        foreach (var change in new Action<Dictionary<string, object?>>[]
        {
            values => values.Remove("configuredName"),
            values => values["configuredName"] = 1,
            values => values.Remove("ignoredFields"),
            values => values["ignoredFields"] = "auto-route",
            values => values["ignoredFields"] = new object[] { 1 },
            values => values.Remove("configRevision"),
            values => values["configRevision"] = " "
        }) Check(!Read(Snapshot(device: change)).Available, "Malformed metadata exposed invented device information");
        Check(!Read(Snapshot(status: values => values.Remove("tunDevice"))).Available,
            "A host without device metadata exposed new device information");
    }

    private static void KeepsTheConfigurationRevisionBound()
    {
        var order = new DesktopStatusOrder();
        var first = Snapshot();
        Check(order.TryAccept(first), "Initial device observation was rejected");
        var next = Snapshot(status: values => values["statusSequence"] = 6UL, device: values =>
        {
            values["configRevision"] = "revision-b";
            values["configuredName"] = "new-config-name";
        });
        Check(order.TryAccept(next) && !order.TryAccept(first), "A delayed status replaced the latest source revision");
        var state = Read(next);
        Check(state.ConfigRevision == "revision-b" && state.ConfiguredName == "new-config-name", "A source change carried over the old name");
    }

    private static TunDeviceState Read(JsonElement status) => TunDeviceState.Read(status);
    private static JsonElement Snapshot(Action<Dictionary<string, object?>>? status = null, Action<Dictionary<string, object?>>? device = null)
    {
        var tun = new Dictionary<string, object?>
        {
            ["configuredName"] = "utun", ["ignoredFields"] = Array.Empty<string>(), ["configRevision"] = "revision-a"
        };
        device?.Invoke(tun);
        var values = new Dictionary<string, object?>
        {
            ["phase"] = "error", ["processState"] = "exited", ["controlState"] = "unknown", ["operation"] = null,
            ["desiredRunning"] = true, ["tun"] = true, ["statusStale"] = false, ["errorCode"] = "tun_device_conflict",
            ["lastError"] = "another network adapter already uses this name",
            ["statusInstance"] = "host-fixture", ["statusSequence"] = 5UL, ["intentRevision"] = 1UL, ["tunDevice"] = tun
        };
        status?.Invoke(values);
        return JsonSerializer.SerializeToElement(values);
    }

    private static void Check(bool condition, string message) { if (!condition) throw new Exception(message); }
}
