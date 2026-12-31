# embed 内嵌默认前端

## 职责
- 干什么：Go embed 的默认前端占位页，无外部 `web/` 目录时兜底，保证单二进制可部署。
- 不干什么：不是正式控制台；正式前端走外部 [web/](../../../../web/README.md) 覆盖，改文字不重编后端。

## 契约关系
- 谁调用我：[interfaces/httpapi](../README.md) 经 `web_embed.go` 的 `EmbeddedWeb` 托管。
- 我调用谁：[控制台 API](../../console/README.md)（正式版）。
- 数据流向：静态 HTML → 浏览器。

## 依赖方向
零依赖静态层；外部 web/ 存在时优先于本目录。

## 状态
骨架占位页。

## 扩展方式与禁止事项
只放兜底页；HTML 里不放任何密钥；不开网页上传入口。
