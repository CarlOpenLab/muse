# RFC-002：产品转向本地知识库——格式范围、技术栈与生态选型

- **状态**：**提议（Proposed，2027-01-01）**——本轮只做了产品定位、格式范围和技术栈选型，以及生态调研；**没有改动任何代码**，`internal/mdedit` 仍是当前唯一的正文编辑器。
- **日期**：2027-01-01
- **相关**：[rfc-001-editor-engine.md](rfc-001-editor-engine.md)、[native-migration.md](native-migration.md)
- **影响范围**：产品定位、文档数据模型、文件格式支持范围、检索与 AI 引用链路
- **决策请求**：批准「知识库优先于编辑器」的定位，并先就下文第 6 节的三个开放问题定方向

---

## 1. 背景

`internal/mdedit` + `internal/mdoc` 这条自研 Markdown 编辑器的路线，实际是在 MyGo 上从零补一个富文本内核：文本布局、光标、选区、IME、表格、公式、Mermaid、图片、链接、撤销都要自己实现。仓库现有 128 个 Go 源文件里，绝大部分服务于这一件事，而它带来的差异化已经不足以支撑后续投入。

结论：**编辑器不是产品，知识库才是。** Muse 的价值应该从「编辑一个 `.md` 文件」转向「管理并利用一个人的全部信息」。

这不代表原生技术路线失败。相反，本轮调研的结论是**继续用 MyGo**（详见第 4、5 节）。

## 2. 定位与主链路

第一版围绕一条闭环，而不是继续打磨写作体验：

```
收集资料 → AI 整理 → 全库检索 → 带出处的问答 → 沉淀成新的知识条目
```

对应的设计约束：

- **原始文件保留，知识统一提取，索引独立存储。** 导入不销毁原件，解析结果与索引另存。
- 支持一种格式 ≠ 为它做一个编辑器。能导入、阅读、检索、引用原文即可。
- 检索与引用定位是核心能力，编辑能力退居次要。

## 3. 文件格式范围

| 阶段 | 格式 | 说明 |
|---|---|---|
| P0 | `.pdf` `.docx` `.md` `.txt` `.html` / URL / 剪贴板 | 覆盖绝大多数资料入口 |
| P1 | `.xlsx` `.csv` `.pptx` `.epub`、源代码、`.json` `.yaml` `.xml` | 结构化与专业资料 |
| P1 | 图片 OCR、扫描版 PDF | 需要额外引擎，独立评估 |
| P2 | 音视频转写、浏览器剪藏、Obsidian / Notion 导入 | 生态接入 |

## 4. 技术栈

| 模块 | 选型 | 备注 |
|---|---|---|
| 桌面框架 | MyGo（保持现状） | 见第 5 节，曾一度考虑 Wails，已否决 |
| 富文本编辑 | 官方 `ui/richtext` | 替换自研内核的前提条件 |
| Markdown 渲染 | 官方 `ui/markdown` | 支持流式、增量解析 |
| UI 组件 | 官方 `ui` + Onevra | 图谱、命令面板、树 |
| 多格式解析 | `gen2brain/folio` | 纯 Go，无 cgo |
| PDF 阅读 | `gen2brain/folio` 或 `gvenusleo/mygo-pdf` | 后者需升级 MyGo，见 5.3 |
| 中文分词 | `go-ego/gse` | Apache-2.0 |
| 全文检索 | SQLite FTS5 | 第一版不引入向量库 |
| 元数据/索引存储 | SQLite（`modernc.org/sqlite`，免 cgo） | |
| 知识图谱 | Onevra `components/graph` | 力导向布局、缩放、双击打开 |
| AI | 复用 `internal/services/ai.go` + `nativeui/aiagent.go` | 现有 13 个工具与审批卡继续用 |
| 向量检索 | 暂缓 | 等 FTS5 + AI 问答验证完再评估 |

### 性能目标（需要 PoC 实测，不是框架保证）

| 指标 | 目标 |
|---|---|
| 冷启动 | < 1.5s |
| 空闲内存（含 WebView 子进程，若用到） | < 150MB |
| 普通文档打开 | < 100ms |
| 万篇文档全文搜索 | < 100ms |
| 列表滚动 | 60fps |

## 5. 生态调研结果

### 5.1 MyGo 官方已具备（v0.9.0，即 `go.mod` 锁定的版本）

| 能力 | 组件 |
|---|---|
| 富文本编辑 | [`ui/richtext`](https://github.com/egoist/mygo/blob/v0.9.0/docs/ui/rich-text-editor.md) |
| Markdown 渲染 | [`ui/markdown`](https://github.com/egoist/mygo/blob/v0.9.0/docs/ui/markdown.md) |
| 虚拟列表 | [`ui.List`](https://github.com/egoist/mygo/blob/v0.9.0/docs/ui/list.md) |
| 树 / 表格 | [`ui.Tree`](https://github.com/egoist/mygo/blob/v0.9.0/docs/ui/tree.md) / [`ui.Table`](https://github.com/egoist/mygo/blob/v0.9.0/docs/ui/table.md) |
| 原生 UI 内嵌网页 | [`ui.WebView`](https://github.com/egoist/mygo/blob/v0.9.0/docs/ui/web-view.md) |
| 完整笔记应用范例 | [`examples/notes`](https://github.com/egoist/mygo/blob/v0.9.0/examples/notes/main.go) |

`ui/richtext` 已覆盖：标题/加粗/颜色/引用/列表、图片与链接、HTML/RTF/Markdown 粘贴、中文输入法内联组字、撤销重做、JSON 序列化、按可见段落排版（官方称 10 万段与 1 千段单帧耗时接近）。

**关键能力**：`ParagraphStyle.ID` + `Document.IdentifyParagraphs()` 提供随编辑、撤销重做和 JSON 存盘存活的稳定段落 ID（`ui/richtext/document.go:408`、`text.go:168`）。这是 AI 引用定位与块级索引的基础，也是替换自研内核最现实的前提。

新版 [v1.0.0-beta.19](https://github.com/egoist/mygo/blob/v1.0.0-beta.19/docs/ui/rich-text-editor.md) 另增富文本表格编辑与自定义块。MyGo 目前处于 1.0 beta 高频发布期（截至本文撰写，最新为 beta.19）。

### 5.2 第三方组件

| 项目 | 许可 | 价值 | 风险 |
|---|---|---|---|
| [`gen2brain/folio`](https://github.com/gen2brain/folio) | Apache-2.0 | 纯 Go 解析 PDF/DOCX/XLSX/PPTX/EPUB/MOBI/CHM/HTML/SVG，逐页出图、取文本、取字符包围盒、目录元数据 | 只读不改；复杂中文 PDF 还原度待实测；无 GitHub Release tag 以外的版本 |
| [`gvenusleo/mygo-pdf`](https://github.com/gvenusleo/mygo-pdf) | MIT | 现成的 MyGo 原生 PDF 查看/批注/搜索，PDFium 后端，三平台 | 携带 PDFium 原生库；v0.7.0 依赖 MyGo v1.0.0-beta.14，**与当前 v0.9.0 不兼容** |
| [`oneo-dev/onevra`](https://github.com/oneo-dev/onevra) | MIT | 侧栏树、命令面板、聊天、流程图、[交互式关系图谱](https://github.com/oneo-dev/onevra/blob/source/v0.2026.18/source/components/graph/graph.go) | 图谱组件在 `source/v0.2026.18` 标注依赖 MyGo v0.7.4，需按版本实测 |
| [`lobehub/lobe-mygo`](https://github.com/lobehub/lobe-mygo) | MIT | Lobe UI 设计语言的 70+ 原生组件、流式 Markdown、简体中文 | 依赖 MyGo v0.10.0 |
| [`go-ego/gse`](https://github.com/go-ego/gse) | Apache-2.0 | 中英文分词，搜索引擎模式 | 词典体积与内存待测 |
| [`blevesearch/bleve`](https://github.com/blevesearch/bleve) | Apache-2.0 | 若 FTS5 不够用时的全文/向量索引备选 | 依赖较重，第一版不引入 |

### 5.3 同方向参考项目

[`iazhan/Papero`](https://github.com/iazhan/Papero)（MIT）：Go + MyGo 原生绘制的本地知识库，已实现块级编辑器、`[[双链]]` 补全与断链保护、知识图谱（用 Onevra graph）、PDF 阅读与全文搜索、`.docx` 读取、Excalidraw 白板。技术组合正是 folio + Onevra + MyGo，**没有 WebView**。

可借鉴其数据组织与链接实现；注意两个已知限制：作者声明只在 Windows 实机验证过，且 PDF 全文索引只取前 50 页。

## 6. 与 RFC-001 的关系（重要）

[RFC-001](rfc-001-editor-engine.md) 曾把正文编辑器改成 MyGo `ui.WebView` + Vue 3 + Milkdown，并在 2026-10-30 **整体废弃、回退全原生**，删除了 `editor-web/`、`webeditor.go`、`nativeui/web/`。

本轮讨论中一度倾向改用 Wails + Vue3 + Tiptap，**该建议已在本 RFC 中否决**，理由：

1. 它等于把 RFC-001 已经走过并主动回退的路再走一遍；
2. MyGo 本身就支持在原生窗口里嵌 `ui.WebView`，需要 PDF.js 之类的 Web 组件时可以局部使用，不必整体迁移；
3. `ui/richtext` 的段落 ID + 虚拟化 + IME 已达到知识库的要求，自研编辑器不再是必须。

## 7. 未完成 / 待定

### 完全没有开始的部分

- **代码零改动。** 本轮只产出本文档。
- 知识库的数据模型（条目、来源、引用、标签、链接）尚未定义。
- SQLite schema、FTS5 虚表与中文分词接入方式未设计。
- 「原文引用 → 段落定位」的锚点方案未定（候选：`richtext` 段落 ID / 文件字节区间 / 自定义块 ID）。
- 导入管道（解析 → 提取 → 索引 → 增量更新）未实现，现有 `files.go` 只有文件树与工作区监听。
- 现有全文搜索只在**当前打开的文档内**做字符串匹配（`nativeui/app.go:917` `refreshSearch` → `findHits`），不是全库检索。
- 现有搜索没有用 SQLite/FTS，全库索引需要新建。
- PDF、DOCX 等格式目前一律按纯文本或「不支持」处理（`services/files.go:136` `isTextFile`、`warnUnsupported`）。

### 需要用户先定的三件事

1. **是否接受为知识库放宽「完全无 WebView」的约束**：PDF 走 PDFium/folio 原生则无需 WebView；若要 OCR 或复杂网页还原，可能得局部嵌。
2. **是否接受升级 MyGo 到 1.0 beta**：决定能否直接用 `mygo-pdf`、`onevra`、`lobe-mygo`。不升级则 PDF 只能用 folio 自绘一套。
3. **是否放弃 `internal/mdedit`**：彻底切到 `ui/richtext`（省维护量，但会丢掉公式排版、Mermaid、Typora 式标记显露等已投入的能力），还是保留它只做「写作视图」、知识库走独立阅读视图。

### 尚未验证的假设

- folio 对中文 PDF 内嵌子集字体的还原效果（Papero 记录了标准 CJK 字体缺 Adobe CMap 会乱码的缺口）。
- `ui/richtext` 的虚拟化、IME 在 Windows + 中文输入法下的真实表现（官方数据是基准测试，非真机）。
- MyGo 各组件间的版本兼容矩阵（本文记录的版本号取自各项目 `go.mod` 声明，未做集成验证）。
- 万篇文档下的索引重建耗时与内存占用。

## 8. 下一步（等第 7 节定向后展开）

1. 用一个 PoC 验证 `ui/richtext` 是否能接替 `internal/mdedit`：中文输入法、长文档、段落 ID 持久化。
2. 用 folio 跑通「导入一个 200 页中文 PDF → 取全文 → 进 FTS5 → 搜到并跳回原文」。
3. 定义知识库数据模型与 SQLite schema。
4. 以上三项都通过，再谈是否删除自研编辑器。
