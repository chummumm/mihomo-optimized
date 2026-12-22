#!/usr/bin/env python3
'''Render the native desktop release notes from the attested build manifest.'''
import json
from pathlib import Path

root = Path(__file__).resolve().parents[1]
info = json.loads((root / 'artifacts/desktop/build-info.json').read_text())
version = info['desktopVersion']
print(f'''随包内核 **{info['coreVersion']}** · 网页面板 **{info['uiVersion']}** · Windows x64

## 本次更新

- 修复安装器原位升级页中文文案乱码（统一使用 UTF-8 BOM 与 `/INPUTCHARSET UTF8` 编译，并在 Windows CI 中增加简体中文输出回归校验）。
- 修复从 `0.2.15`–`0.2.17` 原位覆盖升级时，因 .NET 运行时补丁号变化导致 `preflight` 拦截旧版 `mscordaccore_amd64_amd64_*.dll`（`installer_unknown_runtime_file`）的问题，升级与卸载时自动清理历史版本化 DAC DLL。
- 包含 `0.2.18` 全部变更：参照 Windows 11「设置」重做各页布局、统一 Windows TUN 网卡创建策略（与独立内核一致并自动回收旧版专用网卡）、以及改进代理页实时流量拓扑。

## 下载与安装

- [安装版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-setup.exe)：TUN 用户请选择安装版。
- [便携版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-portable.zip)：退出旧程序后，使用完整新版目录。

首次安装后可在设置中安装桌面服务并开启 TUN。桌面宿主与服务使用协议 v5。

用户配置、日志和更新缓存保存在 `%LOCALAPPDATA%\\Mihomo Optimized`，服务运行数据保存在 `%PROGRAMDATA%\\Mihomo Optimized\\service`；这些运行数据与安装目录中的程序文件分开保存。

自定义目录须位于支持权限保护的本地固定磁盘。安装器会检查目录权限。如果普通用户可替换这个目录，安装器会在写入前提示选择其他位置。

[安装、配置与验证指南](https://github.com/{info['repository']}/blob/{info['uiCommit']}/desktop/README.zh-CN.md) · [桌面与网页源码](https://github.com/{info['repository']}/tree/{info['uiCommit']}) · [内核源码](https://github.com/{info['repository']}/tree/{info['coreCommit']})
''')
