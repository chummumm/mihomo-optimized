#!/usr/bin/env python3
'''Render the native desktop release notes from the attested build manifest.'''
import json
from pathlib import Path

root = Path(__file__).resolve().parents[1]
info = json.loads((root / 'artifacts/desktop/build-info.json').read_text())
version = info['desktopVersion']
print(f'''随包内核 **{info['coreVersion']}** · 网页面板 **{info['uiVersion']}** · Windows x64

## 本次更新

- 首次安装时可选择程序目录。有已登记的安装时，安装包直接显示更新页，列出已安装版本、新版本和原目录。点击「更新」后程序会写回原目录。
- 手动更新与应用内更新都使用已登记的位置，保留配置和订阅。Windows 卸载入口从同一位置清理程序文件、桌面服务和防火墙规则。

## 下载与安装

- [安装版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-setup.exe)：TUN 用户请选择安装版。
- [便携版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-portable.zip)：退出旧程序后，使用完整新版目录。

首次安装后可在设置中安装桌面服务并开启 TUN。桌面宿主与服务使用协议 v5。

用户配置、日志和更新缓存保存在 `%LOCALAPPDATA%\\Mihomo Optimized`，服务运行数据保存在 `%PROGRAMDATA%\\Mihomo Optimized\\service`；这些运行数据与安装目录中的程序文件分开保存。

自定义目录须位于支持权限保护的本地固定磁盘。安装器会检查目录权限。如果普通用户可替换这个目录，安装器会在写入前提示选择其他位置。

[安装、配置与验证指南](https://github.com/{info['repository']}/blob/{info['uiCommit']}/desktop/README.zh-CN.md) · [桌面与网页源码](https://github.com/{info['repository']}/tree/{info['uiCommit']}) · [内核源码](https://github.com/{info['repository']}/tree/{info['coreCommit']})
''')
