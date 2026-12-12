#!/usr/bin/env python3
'''Render the native desktop release notes from the attested build manifest.'''
import json
from pathlib import Path

root = Path(__file__).resolve().parents[1]
info = json.loads((root / 'artifacts/desktop/build-info.json').read_text())
version = info['desktopVersion']
print(f'''随包内核 **{info['coreVersion']}** · 网页面板 **{info['uiVersion']}** · Windows x64

## 本次更新

- 修复域名直连、Fake-IP 和嗅探覆盖后，连接已传输数据但详情中的 IP 仍为空的问题。直连显示最终连接的地址，UDP 显示会话的首个目标。
- 代理连接区分「代理目标」和「远端解析」，无法确认地址时显示「未知」。地址来源同步显示在网页面板和 Windows 连接详情里，IPv6 地址与端口用方括号区分。
- 无需修改配置。展示连接信息不会额外查询 DNS，也不会改变分流策略。

## 下载与安装

- [安装版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-setup.exe)：TUN 用户请选择安装版。
- [便携版](https://github.com/{info['repository']}/releases/download/mihomo-desktop-v{version}/mihomo-desktop-{version}-windows-x64-portable.zip)：退出旧程序后，使用完整新版目录。

首次安装后可在设置中安装桌面服务并开启 TUN。桌面宿主与服务使用协议 v5。

用户配置、日志和更新缓存保存在 `%LOCALAPPDATA%\\Mihomo Optimized`，服务运行数据保存在 `%PROGRAMDATA%\\Mihomo Optimized\\service`；这些运行数据与安装目录中的程序文件分开保存。

自定义目录须位于支持权限保护的本地固定磁盘。安装器会检查目录权限。如果普通用户可替换这个目录，安装器会在写入前提示选择其他位置。

[安装、配置与验证指南](https://github.com/{info['repository']}/blob/{info['uiCommit']}/desktop/README.zh-CN.md) · [桌面与网页源码](https://github.com/{info['repository']}/tree/{info['uiCommit']}) · [内核源码](https://github.com/{info['repository']}/tree/{info['coreCommit']})
''')
