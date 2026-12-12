using System;

namespace Mihomo.Desktop.Services;

internal static class ConnectionDestination
{
    internal static string Format(string ip, string port, string source, Func<string, string> translate)
    {
        if (source == "remote") return translate("远端解析");
        if (source == "unknown" || ip.Length == 0) return translate("未知");

        var address = port.Length == 0 ? ip : ip.Contains(':') ? $"[{ip}]:{port}" : $"{ip}:{port}";
        var label = source switch
        {
            "socket" => "实际连接",
            "proxy" => "代理目标",
            "client" => "客户端目标 · 远端解析",
            "udp" => "首个 UDP 目标",
            _ => ""
        };
        return label.Length == 0 ? address : $"{address} · {translate(label)}";
    }
}
