package httpapi

import "embed"

// 内嵌默认前端（单文件部署兜底）；部署目录存在外部 web/ 时优先外部目录，改 HTML 不重编后端。
//
//go:embed embed/index.html
var EmbeddedWeb embed.FS
