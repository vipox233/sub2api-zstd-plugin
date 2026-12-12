<div align="center">

# Sub2API Zstd Plugin

**更轻量的请求，更可靠的 Codex HTTP 传输**

为 [Sub2API](https://github.com/Wei-Shaw/sub2api) 设计的 OpenAI OAuth 出站传输插件。通过图片优化、Zstd 压缩和连接恢复，改善低带宽环境中的多图与长上下文请求体验。

[![CI](https://github.com/vipox233/sub2api-zstd-plugin/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/vipox233/sub2api-zstd-plugin/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/vipox233/sub2api-zstd-plugin?label=Release&color=2563eb)](https://github.com/vipox233/sub2api-zstd-plugin/releases/latest)
[![Go](https://img.shields.io/github/go-mod/go-version/vipox233/sub2api-zstd-plugin?logo=go&logoColor=white)](go.mod)
[![Linux amd64](https://img.shields.io/badge/Linux-amd64-475569?logo=linux&logoColor=white)](#适用环境)
[![License](https://img.shields.io/badge/License-LGPL--3.0%2B-16a34a)](LICENSE)

[下载插件](https://github.com/vipox233/sub2api-zstd-plugin/releases/latest) · [安装与配置](docs/guidebook/install.md) · [性能测试](docs/validation.md) · [问题反馈](https://github.com/vipox233/sub2api-zstd-plugin/issues)

</div>

## 为什么需要它？

Codex 的截图、工具返回图片与多轮历史会随 HTTP 请求反复上传。当网关出网带宽有限时，几十乃至上百 MB 的 JSON 请求体可能占用大量上传时间。插件在网关内完成请求准备，减少发送给上游的数据量，并提供连接故障恢复与逐请求传输诊断。

<p align="center">
  <img src="docs/assets/bandwidth-benchmark.svg" alt="v1.5.0 合成请求基准：六张 4K 截图 104.01 MB 至 1.65 MB，历史四图 30.92 MB 至 1.14 MB，单张 4K 截图 17.32 MB 至 0.32 MB，长文本 3.67 MB 至 2.16 MB。" width="100%">
</p>

以上为启用图片优化后的 v1.5.0 合成样本，比较原始 JSON 与最终 HTTP 请求体大小（十进制 MB）。六图样本在 5 Mbps 带宽下，单纯发送请求体约需 **166 秒 → 2.6 秒**，实际延迟还取决于准备耗时、代理、网络及上游处理。[实验条件与完整数据 →](docs/validation.md#v150)

## 多轮带图怎么选

从 1.7.0 起，可在「快速设置」切换三种预设，保存后生效。升级默认保留各轮画质。带宽有限时，先试 **低带宽**。控制电脑、读表格或对照旧截图时，优先保留细节。

| 预设 | 最近一组普通图 / 工具图 | 较早图片 | 11 张 JPEG 的实收请求体 |
| --- | --- | --- | ---: |
| 小字优先 | 1080p / 1440p，Q78 | 同最近一组 | 11.05 MB |
| 低带宽 | 均为 720p，Q68 | 540p，最高 Q60 | 1.45 MB |
| 极省流量 | 均为 720p，Q60 | 360p，最高 Q48 | 0.50 MB |

同一份 24.98 MB 合成 JSON，图片分属不同输入项。低分辨率会损失细节，图片从新图转成历史图时还可能影响上游前缀缓存。[5 Mbps 对照测试与复现方法](docs/validation.md#repeated-upload)

## ✨ 核心功能

| 功能 | 说明 |
| :--- | :--- |
| 🖼️ **图片优化** | 对内联 JPEG、静态 PNG 和静态 WebP 进行等比缩放与 JPEG 重编码，支持普通图和工具图独立配置、长图适配及透明背景处理。 |
| ⚡ **Zstd 压缩** | 在换图后压缩 JSON 请求体，支持可调等级、窗口和独立体积上限。 |
| ♻️ **跨轮缓存** | 基于图片内容及转换参数共享缓存，复用历史图与工具图的转换结果，减少重复编码。 |
| 🔗 **连接恢复** | 1.6.0 支持有明确协议证据的连接恢复、可重读请求体、HTTP 415 明文回退及账号/代理维度的压缩冷却。 |
| 📊 **传输诊断** | 分开查看准备、上传、等首字节与首段正文，按最近 30 笔记录计算中位数和 1 秒内出字占比。 |
| 🧠 **资源控制** | 大请求使用匿名临时文件，独立控制准备并发、图片编码并发与超时，准备结束后释放名额。 |

## 工作原理

```mermaid
flowchart TD
    A["客户端 / Codex"] --> B["Sub2API 宿主"]
    B --> C["OAuth HTTP 出站插件"]
    C --> D{"匹配 Codex Responses JSON?"}
    D -->|是| E["图片优化 · 内容缓存"]
    E --> F["Zstd 压缩 · 按配置启用"]
    F --> G["连接复用 · 传输恢复"]
    D -->|其他请求| G
    G --> H["OpenAI 上游 / 可选账号代理"]
    H -->|"流式响应"| B
    C -.-> I["传输统计 · 最近请求"]
```

图片优化和压缩可独立配置。其他 HTTP 请求保持原有正文，响应通过 SDK 流式交还宿主。连接恢复、重试条件及统计口径详见[传输架构](docs/transport.md)。

## 适用环境

| 项目 | 要求 |
| :--- | :--- |
| 宿主 | Sub2API `>= 0.2.19 < 0.3.0`（清单声明兼容范围） |
| 运行平台 | Linux amd64，支持对应架构的容器部署 |
| 插件能力 | `openai.oauth.outbound_transport.v1`，插件协议和 UI Bridge v1 |
| 优化目标 | OpenAI OAuth 账号的 Codex Responses HTTPS POST JSON 请求 |
| 发行方 | `vipox-zstd-20261104`，Ed25519 签名 |

当前优化目标为 `chatgpt.com/backend-api/codex/responses`（含尾部斜杠）。API Key 账号与 WebSocket 使用宿主原有路径。宿主版本兼容状态以实际安装界面为准。

## 🚀 快速开始

1. 打开 [Releases](https://github.com/vipox233/sub2api-zstd-plugin/releases/latest)，下载最新的 `openai-upstream-zstd-<version>-linux-amd64.s2plugin` 和 `trusted-publisher.yaml`。
2. **首次安装**：将发行方公钥合并到宿主 `config.yaml` 的 `plugins.trusted_publishers`，让宿主加载更新后的配置。
3. 在 Sub2API 插件管理上传签名包，启用插件，并按宿主设置为相应 OAuth 账号选用该传输能力。
4. 打开插件面板，选择预设并保存。发送两轮带截图的 HTTP 对话，在「响应速度」和「最近传输」中查看效果。

升级时先停用旧版，再上传同 ID 和发行方的新包并重新启用，已保存的配置会沿用。首次部署与版本迁移详见[安装手册](docs/guidebook/install.md)。

### 推荐起步配置

| 设置 | 建议 / 默认值 |
| :--- | :--- |
| 图片优化 | 多图场景建议开启（新装默认关闭） |
| 普通图 / 工具图 | 1080p / 1440p，等比缩放 |
| JPEG 画质 | 78 |
| 图片替换门槛 | 8 KiB |
| Zstd 等级 / 窗口 | 5 / 8 MiB |
| 换图请求体上限 | 0（不限；按原始 JSON 计算） |
| 压缩请求体上限 | 512 MiB（按换图后 JSON 计算） |
| 大请求准备并发 | 4 |

小字截图可适当提高画质或尺寸。需要原始像素坐标时，工具图可选择原尺寸。完整参数与调优建议见[安装与配置](docs/guidebook/install.md)。

## 🛠️ 本地开发

```bash
git clone https://github.com/vipox233/sub2api-zstd-plugin.git
cd sub2api-zstd-plugin
make vet
go test -race ./...
make ui-test
make build
```

使用 `go.mod` 声明的 Go 工具链和 Node.js 24。Linux amd64 可执行文件生成于 `dist/bin/linux-amd64/`。独立构建签名包时请使用自己的发行方密钥，详见[开发与发布](docs/development.md)。

## 📚 文档

| 文档 | 内容 |
| :--- | :--- |
| [安装与配置](docs/guidebook/install.md) | 公钥信任、安装升级、参数配置及日常调优 |
| [传输架构](docs/transport.md) | 请求生命周期、连接与重试策略、统计口径 |
| [基准与验证](docs/validation.md) | 带宽基准、故障注入、并发和长时间运行验证 |
| [开发与发布](docs/development.md) | 构建、测试、签名、自动发布与本地归档 |
| [版本历史](docs/history.md) | 主要改动与设计演进 |

## 🤝 反馈与致谢

欢迎通过 [Issues](https://github.com/vipox233/sub2api-zstd-plugin/issues) 反馈问题，或提交 Pull Request。反馈时附上插件与宿主版本、关键设置、复现步骤及脱敏后的面板统计。

感谢 [Wei-Shaw / Sub2API](https://github.com/Wei-Shaw/sub2api)、[feeeei / sub2api-plugin-framework](https://github.com/feeeei/sub2api-plugin-framework) 和 [klauspost / compress](https://github.com/klauspost/compress) 等开源项目。

## License

新增插件代码采用 [GNU LGPL v3.0 或更高版本](LICENSE)。依赖许可及技术来源见 [NOTICE.md](NOTICE.md)、[GPL v3.0](LICENSE-GPL-3.0.txt) 和 [Go License](LICENSE-Go.txt)。

本项目是个人维护的第三方插件。
