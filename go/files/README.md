# 可选 NAS 文件服务

`github.com/LuYifei2011/tos-app-kit/go/files` 是 Go module 内的独立子包，为文件对话框提供元数据查询，也可由 Go 后端直接读取 NAS 文件。根包不导入它；应用显式调用 `Register` 才启用接口，服务不创建监听器、不修改全局 mux、不启动后台任务。文件选择自 v0.3.0 起可用，已发布版本的安装命令为 `go get github.com/LuYifei2011/tos-app-kit/go@v0.4.0`。

TOS 接口使用当前登录用户的权限，与应用后端服务账号的文件访问权限可能不同，因此前端能选中路径并不保证后端能读取或处理。若所选文件需要交给应用后端处理，通常建议使用按后端实际运行身份检查权限的自定义文件服务/provider，而不是直接使用 TOS 目录接口。

## 接入已有 Go 应用

```go
import (
    "net/http"
    nasfiles "github.com/LuYifei2011/tos-app-kit/go/files"
)

func registerFiles(mux *http.ServeMux) (*nasfiles.Handler, error) {
    handler, err := nasfiles.NewHandler(nasfiles.Options{
        AppID: "my-app",
        // 可选：进一步限制可访问目录，不能扩大 TOS 用户权限。
        // AllowedRoots: []string{"/Volume1/documents"},
    })
    if err != nil {
        return nil, err
    }
    handler.Register(mux)
    return handler, nil
}
```

将 mux 交给应用已有的 HTTP server 和 TOS socket 生命周期管理；关闭应用时调用 `handler.Close()` 释放空闲上游连接。应用可根据自己的配置决定是否调用上述函数，不需要该功能时直接省略导入和注册。可编译的示例见 [example_test.go](example_test.go)。

对应前端：

```ts
import { createTosApp } from 'tos-app-core'
import { createTosAppVue } from 'tos-app-core/vue'

const core = createTosApp({ id: 'my-app', files: true })
const tos = createTosAppVue(core)
// 使用现有 Vue 初始化：createApp(App).use(tos).mount('#app')
```

```vue
<script setup lang="ts">
import { ref } from 'vue'
import { TosPathInput } from 'tos-app-ui-kit'
import 'tos-app-ui-kit/tokens.css'
import 'tos-app-ui-kit/base.css'
import 'tos-app-ui-kit/style.css'
const output = ref('')
</script>

<template>
  <label for="output">输出目录</label>
  <TosPathInput id="output" v-model="output" kind="directory" :editable="false" />
</template>
```

浏览器仍需使用 core 和 UI kit 包，Go module 提供后端接口。前端可选项详见 [core 文档](../../packages/tos-app-core/README.md#nas-文件服务)。已有后端可以实现下述契约或传入自定义 provider，无需使用此子包。

## 在 Go 后端读取文件

以下 API 自 v0.4.0 起可用。本地联调可用 Go workspace 同时引用应用模块和本仓库的 `go/`。创建一次 `Handler` 即可在多个请求间复用。纯后端调用无需 `Register`，也无需构造内部 HTTP 请求或解析选择器响应。

| 调用 | 行为 |
| --- | --- |
| `h.List(r, "")` | 返回当前会话可访问的根目录。传目录路径时返回完整分页结果 `*Directory` |
| `h.Stat(r, name)` | 返回 `*Entry`。路径缺失时 `errors.Is(err, fs.ErrNotExist)` 成立，权限拒绝可用 `fs.ErrPermission` 判断 |
| `h.Open(r, name)` | 重新认证并核对共享根、祖先、文件类型和大小，返回 `*File`。第一次读取时请求内容 |
| `f.Size()`、`f.Entry()` | 打开时的字节数和元数据副本 |
| `f.Read(p)`、`f.Seek(off, whence)` | 连续读取复用一个响应。改变位置后在下次读取时重新发起请求 |
| `f.ReadAt(p, off)` | 可并发调用，独立于顺序游标。跨文件尾返回已读字节数和 `io.EOF`，上游提前结束返回 `io.ErrUnexpectedEOF` |
| `f.ReadRanges(...)` | 一个请求读取多个不相交的区间。按偏移升序传入非空缓冲区，区间必须位于文件内。按各分段的 `Content-Range` 匹配，失败时丢弃全部结果 |
| `f.Verify()` | 重新查询当前权限、大小和修改时间。检测到变化时返回 `ErrFileChanged` |
| `f.Close()` | 中断在途读取并关闭响应。不要跨用户、跨请求保存文件句柄 |
| `files.ErrorInfo(err)` | 取文件服务的 HTTP 状态和稳定错误码，例如 `404 / FILE_NOT_FOUND` 与 `404 / FILE_DIRECTORY_NOT_FOUND`。按 Go 约定单独处理正常的 `io.EOF` |

例如在请求处理函数中读取 ZIP 目录，`h` 是已配置的 handler，`r` 是当前用户的请求。完整示例见 [example_test.go](example_test.go)。

```go
func zipCount(h *nasfiles.Handler, r *http.Request, name string) (int, error) {
    f, err := h.Open(r, name)
    if err != nil {
        return 0, err
    }
    defer f.Close()
    z, err := zip.NewReader(f, f.Size())
    if err != nil {
        return 0, err
    }
    if err := f.Verify(); err != nil {
        return 0, err
    }
    return len(z.File), nil
}
```

计算整文件摘要可用 `io.Copy(hash, f)`，处理完后调用 `f.Verify()`。只处理一个片段可用 `io.NewSectionReader(f, offset, length)`。如果已知文件至少有 32 字节，可同时读首尾各 16 字节。

```go
head, tail := make([]byte, 16), make([]byte, 16)
err = f.ReadRanges(
    nasfiles.Range{Offset: 0, Data: head},
    nasfiles.Range{Offset: f.Size() - int64(len(tail)), Data: tail},
)
```

读取使用当前用户的 `fileDownload`，不会用服务账号打开本地路径。区间响应必须是 `206`，起止位置、总大小和实际长度必须吻合。忽略 Range 的 `200`、错误页或无效编码均会失败。已知修改时间时发送 `If-Unmodified-Since`，并比对返回的 `Last-Modified`。遇到 `412` 或文件变化应丢弃结果，重新打开。修改时间精度为秒，同秒等长替换或缺少时间信息时无法保证多次读取来自同一版本。

文件的生命周期受 `r.Context()` 约束。长时间顺序读取沿用该上下文以及平台连接、响应头超时，应用应为任务设置合适的截止时间。关闭 handler 前先结束读取。应用自行限制业务路径、输入大小和并发量。

## 配置

| 选项 | 默认及含义 |
| --- | --- |
| `AppID` | 必填，必须与前端和网关应用 ID 一致 |
| `PathPrefix` | `/api/files`；例如 `/api/picker` 对应前端 `files: { base: '/picker' }` |
| `AllowedRoots` | `nil` 使用当前用户共享目录；非 nil 空切片禁用全部目录；否则与 TOS 共享目录取交集，可限制到某个子目录 |
| `PlatformURL` | `http://127.0.0.1:8181`，只接受字面量 loopback IP 的 HTTP(S) origin；由应用配置，不能取自用户请求 |
| `RequestTimeout` | 25 秒，分别限制一次完整元数据操作（含认证、祖先复核和分页）、一次 `ReadAt` 或一次 `ReadRanges` |
| `MaxEntries` | 100,000；可设为 1–100,000，超限返回错误，不返回不完整列表 |

只通过 TOS 本机 API 获取数据，继承当前请求的 `TMSESSNAME`、CSRF，以及存在时的 `userName` Cookie。调用 `List`、`Stat` 或 `Open` 时验证来源、会话、共享根和目标路径，忽略系统目录和平台标记的链接，逐级检查祖先目录。文件句柄仅保留本次读取所需的会话信息，每次下载均由 TOS 按该会话授权。禁止上游重定向和环境代理，单次上游 JSON 响应最大 8 MiB，文件内容按流读取。

允许规范的 `/VolumeN/<share>/...` 绝对路径，以及 TOS 返回的 `/VolumeN/homes/<user>` 或 `/home/<user>`；不提供卷根、`/home`、聚合 homes 根、`@` 系统目录或 `#recycle`。路径必须来自当前用户共享目录，并满足应用限制。共享根的 `parentPath` 为 `null`，用户不能通过上一级按钮越过允许范围。

## HTTP 契约

注册路径同时支持应用后端直连、`/<AppID>` 和 `/v2/proxy/<AppID>` 网关前缀。仅支持 GET 和同源 OPTIONS；GET 要求有效的 TOS 会话和匹配 CSRF。

| 请求 | 成功响应 |
| --- | --- |
| `GET /api/files/list` | `{ "directory": null, "parentPath": null, "entries": [...] }`，可访问共享根 |
| `GET /api/files/list?path=...` | `{ "directory": {...}, "parentPath": "..." 或 null, "entries": [...] }`，聚合全部分页，文件夹优先 |
| `GET /api/files/stat?path=...` | `{ "entry": {...} }`；仅明确缺失的叶子目标返回 `{ "entry": null }` |

条目为 `{ path, name, kind: "file" | "directory", size?, modifiedAt? }`。`size` 为字节数，`modifiedAt` 为 UTC RFC3339，平台缺省字段时省略。目录为空时 `entries` 是空数组。

错误返回 `{ "code": "FILE_...", "error": "..." }`，不透传上游正文或凭据：400 路径/查询不合法，401 会话无效，403 来源不符，404 目录不存在，409 文件权限不足或分页期间目录变化，413 条目超限，502 无效上游响应，503 上游不可用，504 超时。文件权限错误采用 409，避免触发 core 的应用级 403 访问阻断；用户可返回共享根选择其他目录。

保存模式只选择路径。权限拒绝、父目录缺失、网络失败或格式错误均不会被当成新文件；服务只在 TOS 明确报告叶子不存在（`folderInfoAll` 错误码 104 或 120）时返回 `entry: null`。选择结果不代表写入权限：应用执行实际读取、创建或覆盖时，应再次依据当前用户检查路径和权限，并原子处理同名冲突。`overwrite: true` 表示用户确认，不是服务端授权。

平台协议依据 TOS 7 官方 [文件 API](https://help.terra-master.com/cn/developer/api/details) 与 [通用响应和错误码](https://help.terra-master.com/cn/developer/api/general)。使用 `homeList`、`list`、`folderInfoAll` 和 `fileDownload`。2026-12-13 在已登录的 TOS 桌面同源验证了个人目录、缺失码 120、单区间和多区间下载。使用文件修改时间请求单区间得到 206，使用过期时间得到 412。Go 测试使用模拟平台，应用后端在目标 NAS 上的转发和大文件性能仍待验证。
