#!/usr/bin/env python3
'''Render the native desktop release notes from the attested build manifest.'''
import json
from pathlib import Path

root = Path(__file__).resolve().parents[1]
info = json.loads((root / 'artifacts/desktop/build-info.json').read_text())
version = info['desktopVersion']
print(f'''随包内核 **{info['coreVersion']}** · 网页面板 **{info['uiVersion']}** · Windows x64

## 本次更新

- 除主页外，各页参照 Windows 11「设置」重做布局：统一行卡片、可展开次要项和页内列表搜索；DNS 缓存与统计口径移至页面底部。
- 统一 Windows TUN 网卡创建策略，与独立内核使用同一套 Wintun 网卡身份并自动回收旧版专用网卡；仅在服务中的运行内核上切换 TUN，开启被拒时保留代理运行。
- 改进代理页实时流量拓扑（同步网页面板）：区分经策略组与「直达出口」通道连线，卡片按配置顺序固定，悬停可查看整条链路。

## 下载与安装

- [安装版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-setup.exe)：TUN 用户请选择安装版。
- [便携版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-portable.zip)：退出旧程序后，使用完整新版目录。

首次安装后可在设置中安装桌面服务并开启 TUN。桌面宿主与服务使用协议 v5。

用户配置、日志和更新缓存保存在 `%LOCALAPPDATA%\\Mihomo Optimized`，服务运行数据保存在 `%PROGRAMDATA%\\Mihomo Optimized\\service`；这些运行数据与安装目录中的程序文件分开保存。

自定义目录须位于支持权限保护的本地固定磁盘。安装器会检查目录权限。如果普通用户可替换这个目录，安装器会在写入前提示选择其他位置。

[安装、配置与验证指南](https://github.com/{info['repository']}/blob/{info['uiCommit']}/desktop/README.zh-CN.md) · [桌面与网页源码](https://github.com/{info['repository']}/tree/{info['uiCommit']}) · [内核源码](https://github.com/{info['repository']}/tree/{info['coreCommit']})
''')
