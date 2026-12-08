package server

import (
	"strings"
	"testing"
)

// TestWebUIAttachThumbOnSend 锁定「发出后立刻能看到缩略图」这条前端契约。
//
// 回归点：runTurn 只把正文传给 addUserMsg 时，本轮气泡里没有附件清单 →
// 图片不渲染缩略图，正文还残留一串 @file:<abs> 路径，用户必须刷新页面
// （从落盘历史读回 m.attachments）才看得到预览。
// 后端落盘链路（attachmentsFromRefs → convMessage.Attachments → 历史接口）
// 由 workspace_test.go / webstore 相关测试覆盖，这里守前端。
func TestWebUIAttachThumbOnSend(t *testing.T) {
	b, err := webuiFS.ReadFile("webui/app.js")
	if err != nil {
		t.Fatalf("读取内嵌 app.js: %v", err)
	}
	js := string(b)

	cases := []struct{ name, want string }{
		{"runTurn 接收附件参数", "async function runTurn(text, targetConv, attachments)"},
		{"runTurn 渲染本轮附件", "addUserMsg(text, undefined, attachments)"},
		{"send 发送前快照附件", "const sentAttach = pendingAttach.slice();"},
		{"send 把附件交给 runTurn", "runTurn(text, undefined, sentAttach)"},
		{"steer 插话也带附件", "addSteerMsg(convId, text, sentAttach)"},
		{"正文剥掉本轮 @file: 引用", `drop.add("@file:" + p);`},
		// 缩略图点开要能全屏缩放查看（不是只能看个静态大图）
		{"lightbox 全屏舞台", `'<div class="lightbox-stage">`},
		{"lightbox 滚轮缩放", `stage.addEventListener("wheel"`},
		{"lightbox 拖动平移", `stage.addEventListener("pointerdown"`},
		{"lightbox 缩放锚点函数", `function lbZoomAt(cx, cy, factor)`},
	}
	for _, c := range cases {
		if !strings.Contains(js, c.want) {
			t.Errorf("%s：app.js 缺少 %q", c.name, c.want)
		}
	}
}
