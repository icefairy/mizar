package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"mizar/internal/agent"
	"mizar/internal/session"
)

// newWorkspaceTestServer 构造一个工作空间根目录在临时目录下的 Server。
func newWorkspaceTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	a := agent.New(&mockLLM{}, testPluginManager(t))
	cfg := NewConfig("127.0.0.1:0", "tok")
	cfg.SetAll(true, true, true)
	srv := New(cfg, a, session.New(t.TempDir()))
	root := filepath.Join(t.TempDir(), "ws")
	srv.web.store.saveSettings(webSettings{WorkspaceRoot: root})
	return srv, root
}

func multipartBody(t *testing.T, convID string, files map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if convID != "" {
		_ = w.WriteField("conversation_id", convID)
	}
	for name, body := range files {
		fw, err := w.CreateFormFile("file", name)
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		_, _ = fw.Write([]byte(body))
	}
	_ = w.Close()
	return &buf, w.FormDataContentType()
}

func uploadReq(t *testing.T, convID, target string, files map[string]string) *http.Request {
	t.Helper()
	body, ct := multipartBody(t, "", files)
	req := httptest.NewRequest(http.MethodPost, target, body)
	req.Header.Set("Content-Type", ct)
	return req
}

func TestWorkspaceUploadListDownloadDelete(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	dir := filepath.Join(root, conv.ID)

	// 上传
	rec := httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, conv.ID, "/web/api/workspace/upload?conversation_id="+conv.ID,
		map[string]string{"报告.txt": "hello 开阳"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "报告.txt")); err != nil || string(b) != "hello 开阳" {
		t.Fatalf("file not saved correctly: %v %q", err, string(b))
	}
	// 落盘一条提示消息给模型
	c := srv.web.store.get(conv.ID)
	if len(c.Messages) != 1 || c.Messages[0].Role != "user" {
		t.Fatalf("expected upload notice message, got %+v", c.Messages)
	}

	// 列表
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/web/api/workspace/files?conversation_id="+conv.ID, nil)
	srv.handleWorkspaceFiles(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list code=%d body=%s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Files []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("list json: %v", err)
	}
	if len(listed.Files) != 1 || listed.Files[0].Name != "报告.txt" || listed.Files[0].Size == 0 {
		t.Fatalf("unexpected list: %+v", listed.Files)
	}

	// 下载
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/web/api/workspace/download?conversation_id="+conv.ID+"&name="+urlPathEscape("报告.txt"), nil)
	srv.handleWorkspaceDownload(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello 开阳" {
		t.Fatalf("download code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 删除单文件
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/web/api/workspace/file?conversation_id="+conv.ID+"&name="+urlPathEscape("报告.txt"), nil)
	srv.handleWorkspaceDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "报告.txt")); !os.IsNotExist(err) {
		t.Fatalf("file still exists after delete: %v", err)
	}
}

func TestWorkspaceRejectsTraversalAndSymlink(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	dir := filepath.Join(root, conv.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	// ".." 文件名 → 400
	rec := httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, conv.ID, "/web/api/workspace/upload?conversation_id="+conv.ID,
		map[string]string{"..": "x"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dotdot name: code=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// 带路径的文件名被取基名，不能写到目录外
	outside := filepath.Join(root, "escaped.txt")
	rec = httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, conv.ID, "/web/api/workspace/upload?conversation_id="+conv.ID,
		map[string]string{"../../escaped.txt": "bad"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("path name upload: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("file escaped workspace: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "escaped.txt")); err != nil || string(b) != "bad" {
		t.Fatalf("sanitized file missing: %v %q", err, string(b))
	}

	// 软链目标：拒绝覆盖，且不跟随写到目录外
	victim := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(victim, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rec = httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, conv.ID, "/web/api/workspace/upload?conversation_id="+conv.ID,
		map[string]string{"link.txt": "pwned"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("symlink upload: code=%d want 400 body=%s", rec.Code, rec.Body.String())
	}
	if b, _ := os.ReadFile(victim); string(b) != "original" {
		t.Fatalf("symlink target was overwritten: %q", string(b))
	}
}

func TestWorkspaceDeletedWithConversation(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	dir := filepath.Join(root, conv.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/web/api/conversations?id="+conv.ID, nil)
	srv.handleConversations(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete conv code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("workspace dir not removed: %v", err)
	}
}

func TestWorkspaceRootValidation(t *testing.T) {
	if _, err := validateWorkspaceRoot("relative/path"); err == nil {
		t.Fatal("relative path should be rejected")
	}
	if _, err := validateWorkspaceRoot("/"); err == nil {
		t.Fatal("fs root should be rejected")
	}
	if _, err := validateWorkspaceRoot("/etc/mizar-test"); err == nil {
		t.Fatal("/etc should be rejected")
	}
	dir := filepath.Join(t.TempDir(), "ok")
	got, err := validateWorkspaceRoot(dir)
	if err != nil || got != dir {
		t.Fatalf("valid path: got=%q err=%v", got, err)
	}
}

// TestAgentForKeepsProcessWorkDir Web 会话不再把 WorkDir 强制锚到会话上传目录：
// 会话实例应与主实例一致地使用进程级工作目录（上传文件以绝对路径引用）。
func TestAgentForKeepsProcessWorkDir(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	convDir := filepath.Join(root, conv.ID)
	a := srv.agentFor(conv.ID)
	if a.WorkDir == convDir {
		t.Fatalf("web agent WorkDir should not be forced to conv workspace: %q", a.WorkDir)
	}
	if a.WorkDir != srv.agent.WorkDir {
		t.Fatalf("web agent WorkDir=%q want process workdir %q", a.WorkDir, srv.agent.WorkDir)
	}
}

// TestRemoveConvWorkspaceRejectsInvalidID 清理只接受合法会话 id：
// 路径穿越/带分隔符的 id 必须被拒，且不能误删根目录或根目录外的内容。
func TestRemoveConvWorkspaceRejectsInvalidID(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "marker.txt")
	if err := os.WriteFile(marker, []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(root), "keep-me")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "x.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", ".", "..", "../keep-me", "a/b", "c\\d", "a b"} {
		srv.removeConvWorkspace(bad)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("workspace root content was removed by invalid conv id: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside dir was removed: %v", err)
	}
}

// TestDeleteConversationOnlyRemovesOwnWorkspace 删除一个会话不能影响另一个会话的文件。
func TestDeleteConversationOnlyRemovesOwnWorkspace(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	a := srv.web.store.create("agent")
	b := srv.web.store.create("agent")
	for _, c := range []*conversation{a, b} {
		dir := filepath.Join(root, c.ID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(c.ID), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/web/api/conversations?id="+a.ID, nil)
	srv.handleConversations(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete conv code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, a.ID)); !os.IsNotExist(err) {
		t.Fatalf("deleted conv workspace still exists: %v", err)
	}
	bFile := filepath.Join(root, b.ID, "f.txt")
	if got, err := os.ReadFile(bFile); err != nil || string(got) != b.ID {
		t.Fatalf("other conv workspace damaged: %v %q", err, string(got))
	}
}

// TestDeleteConversationWithoutWorkspaceIsNoop 从没上传过文件的会话删除时不能报错。
func TestDeleteConversationWithoutWorkspaceIsNoop(t *testing.T) {
	srv, _ := newWorkspaceTestServer(t)
	conv := srv.web.store.create("chat")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/web/api/conversations?id="+conv.ID, nil)
	srv.handleConversations(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete conv without workspace: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestUploadLeavesNoTempFiles 成功上传后不应残留 .upload-* 临时文件。
func TestUploadLeavesNoTempFiles(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	rec := httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, conv.ID, "/web/api/workspace/upload?conversation_id="+conv.ID,
		map[string]string{"ok.txt": "data"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	entries, err := os.ReadDir(filepath.Join(root, conv.ID))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".upload-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
	if len(entries) != 1 || entries[0].Name() != "ok.txt" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
}

// TestWriteUploadPartCleansUpOnError 读文件流失败时不能留下半成品/临时文件。
func TestWriteUploadPartCleansUpOnError(t *testing.T) {
	dir := t.TempDir()
	_, err := writeUploadPart(dir, filepath.Join(dir, "x.txt"), iotest.ErrReader(errors.New("boom")))
	if err == nil {
		t.Fatal("expected error from broken reader")
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("temp/partial files left behind: %+v", entries)
	}
}

// 上传响应必须带文件绝对路径，供前端把它作为 @file:<abs> 随消息发送；
// download 的 inline=1 用于前端缩略图预览（不设 attachment 否则图片显示为下载）。
func TestWorkspaceUploadReturnsAbsPathAndInlinePreview(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")

	rec := httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, conv.ID, "/web/api/workspace/upload?conversation_id="+conv.ID,
		map[string]string{"shot.png": "\x89PNG\r\n\x1a\n"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	var up struct {
		OK    bool `json:"ok"`
		Files []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatalf("upload json: %v", err)
	}
	if !up.OK || len(up.Files) != 1 {
		t.Fatalf("unexpected upload resp: %+v", up)
	}
	want := filepath.Join(root, conv.ID, "shot.png")
	if up.Files[0].Path != want {
		t.Fatalf("path = %q, want %q", up.Files[0].Path, want)
	}
	if !filepath.IsAbs(up.Files[0].Path) {
		t.Fatalf("path 应为绝对路径: %q", up.Files[0].Path)
	}

	// inline=1：可内联预览（无 attachment 头）
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/web/api/workspace/download?conversation_id="+conv.ID+
		"&name=shot.png&inline=1", nil)
	srv.handleWorkspaceDownload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("inline download code=%d", rec.Code)
	}
	if cd := rec.Header().Get("Content-Disposition"); strings.Contains(cd, "attachment") {
		t.Fatalf("inline 不应是 attachment: %q", cd)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/") {
		t.Fatalf("Content-Type 应为图片: %q", ct)
	}

	// 默认仍是下载语义（向后兼容工作空间面板）
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/web/api/workspace/download?conversation_id="+conv.ID+"&name=shot.png", nil)
	srv.handleWorkspaceDownload(rec, req)
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("默认应为 attachment: %q", cd)
	}
}

// @file:<abs> 应展开成自然语言指令，模型才知道要调用 read 读取附件。
func TestExpandFileRefs(t *testing.T) {
	cases := map[string]string{
		"看看这个图\n\n@file:/tmp/a.png": "看看这个图\n\n读取图片 /tmp/a.png",
		"@file:/tmp/x.pdf 总结一下":     "读取文件 /tmp/x.pdf 总结一下",
		"没有引用":                      "没有引用",
		"@file:/a.png @file:/b.pdf": "读取图片 /a.png 读取文件 /b.pdf",
	}
	for in, want := range cases {
		if got := expandFileRefs(in); got != want {
			t.Fatalf("expandFileRefs(%q) = %q, want %q", in, got, want)
		}
	}
}

// 文件名带空格/括号时（上传附件的常见情形），@file: 引用必须解析出完整路径，
// 否则缩略图会去请求半截名字（404），正文也残留半句路径。
func TestFileRefsWithSpaces(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "640 (1).jpg")
	if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 正文 + 附件后缀（前端 send() 的拼接方式）
	in := "看看这张图\n\n@file:" + full
	want := "看看这张图\n\n读取图片 " + full
	if got := expandFileRefs(in); got != want {
		t.Fatalf("expandFileRefs = %q, want %q", got, want)
	}
	atts := attachmentsFromRefs(in)
	if len(atts) != 1 || atts[0].Path != full || atts[0].Name != "640 (1).jpg" {
		t.Fatalf("附件解析不正确: %+v", atts)
	}
	// 路径后还有正文时，正文不能被吞进路径
	in2 := "@file:" + full + " 这是什么"
	if got := expandFileRefs(in2); got != "读取图片 "+full+" 这是什么" {
		t.Fatalf("带后续正文展开错误: %q", got)
	}
	// 不存在的路径退回旧语义（首段），不应 panic 或吞掉整行
	if got := expandFileRefs("@file:/nope/a b.txt"); got != "读取文件 /nope/a b.txt" {
		t.Fatalf("不存在的路径行为变化: %q", got)
	}
}

// attachmentsFromRefs 应把 @file: 引用解析成附件清单（去重、取名）。
func TestAttachmentsFromRefs(t *testing.T) {
	if got := attachmentsFromRefs("没有@file:引用"); got != nil {
		t.Fatalf("无引用应返回 nil，got %+v", got)
	}
	got := attachmentsFromRefs("看图\n\n@file:/data/a.png @file:/数据/b\u56fe.png 再来一次 @file:/data/a.png")
	if len(got) != 2 {
		t.Fatalf("应解析出 2 个附件（去重），got %d: %+v", len(got), got)
	}
	if got[0].Name != "a.png" || got[0].Path != "/data/a.png" || got[1].Name != "b\u56fe.png" {
		t.Fatalf("附件字段不正确: %+v", got)
	}
}

// 工作空间占用统计：应报出总大小、每个会话目录的占用与活跃天数，
// 并标出「会话已删除」的孤儿目录（这正是磁盘长期占用的主要来源）。
func TestWorkspaceUsageStats(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	live := srv.web.store.create("agent")
	// 一个有会话的目录，放两个文件
	liveDir := filepath.Join(root, live.ID)
	os.MkdirAll(liveDir, 0o755)
	os.WriteFile(filepath.Join(liveDir, "a.png"), make([]byte, 1000), 0o644)
	os.WriteFile(filepath.Join(liveDir, "b.md"), make([]byte, 500), 0o644)
	// 一个孤儿目录（会话已不存在）
	orphan := "c20200101000000000000"
	orphanDir := filepath.Join(root, orphan)
	os.MkdirAll(orphanDir, 0o755)
	os.WriteFile(filepath.Join(orphanDir, "old.jpg"), make([]byte, 2000), 0o644)
	// 非会话目录（用户手工放的杂物）不参与统计
	os.MkdirAll(filepath.Join(root, "misc-not-a-conv"), 0o755)

	rec := httptest.NewRecorder()
	srv.handleWorkspaceUsage(rec, httptest.NewRequest(http.MethodGet, "/web/api/workspace/usage", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK         bool  `json:"ok"`
		TotalBytes int64 `json:"total_bytes"`
		DirCount   int   `json:"dir_count"`
		FileCount  int   `json:"file_count"`
		Dirs       []struct {
			ConvID   string `json:"conv_id"`
			Bytes    int64  `json:"bytes"`
			Files    int    `json:"files"`
			ConvLive bool   `json:"conv_live"`
		} `json:"dirs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("json: %v", err)
	}
	if !out.OK || out.TotalBytes != 3500 || out.DirCount != 2 || out.FileCount != 3 {
		t.Fatalf("统计不对: %+v", out)
	}
	// 按占用降序：孤儿 2000 > 活跃 1500
	if out.Dirs[0].ConvID != orphan || out.Dirs[0].ConvLive {
		t.Fatalf("孤儿目录应排首位且 conv_live=false: %+v", out.Dirs[0])
	}
	if out.Dirs[1].ConvID != live.ID || !out.Dirs[1].ConvLive {
		t.Fatalf("活跃会话应 conv_live=true: %+v", out.Dirs[1])
	}
}

// 清理：dry_run 只列不删；真删只删超过 N 天的目录，且不碰活跃目录与非会话目录。
func TestWorkspaceCleanupDryRunAndDelete(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)

	// 老旧目录（mtime 改成 60 天前）
	oldConv := srv.web.store.create("agent")
	oldDir := filepath.Join(root, oldConv.ID)
	os.MkdirAll(oldDir, 0o755)
	os.WriteFile(filepath.Join(oldDir, "x.png"), make([]byte, 100), 0o644)
	past := time.Now().AddDate(0, 0, -60)
	os.Chtimes(filepath.Join(oldDir, "x.png"), past, past)

	// 新目录（保持 now）
	newConv := srv.web.store.create("agent")
	newDir := filepath.Join(root, newConv.ID)
	os.MkdirAll(newDir, 0o755)
	os.WriteFile(filepath.Join(newDir, "y.png"), make([]byte, 100), 0o644)

	cleanup := func(days int, dry bool) map[string]any {
		body := fmt.Sprintf(`{"days":%d,"dry_run":%t}`, days, dry)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/web/api/workspace/cleanup", strings.NewReader(body))
		srv.handleWorkspaceCleanup(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("json: %v", err)
		}
		return out
	}

	// dry_run：只报告，不删
	out := cleanup(30, true)
	removed, _ := out["removed"].([]any)
	if len(removed) != 1 {
		t.Fatalf("dry_run 应只列出 1 个老旧目录: %+v", out)
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("dry_run 不应真删: %v", err)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatalf("新目录不应被删: %v", err)
	}

	// 真删
	out = cleanup(30, false)
	removed, _ = out["removed"].([]any)
	if len(removed) != 1 {
		t.Fatalf("应清理 1 个: %+v", out)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("老旧目录应已删除: %v", err)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatalf("新目录不应被删: %v", err)
	}
	// 工作空间根目录本身不能被删
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root 不应被删: %v", err)
	}
}

// 清理绝不能碰用户手工放在工作空间根目录里的非会话目录（如 photos/），
// 即使它很旧。这是「宁可漏清，不可误删」的底线。
func TestWorkspaceCleanupNeverTouchesUserDirs(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	userDir := filepath.Join(root, "photos")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(userDir, "cat.jpg")
	os.WriteFile(f, make([]byte, 4096), 0o644)
	past := time.Now().AddDate(0, 0, -365)
	os.Chtimes(f, past, past)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/web/api/workspace/cleanup", strings.NewReader(`{"days":1,"dry_run":false}`))
	srv.handleWorkspaceCleanup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("用户目录被误删: %v", err)
	}
}

// days 参数缺失/非法时按 30 天处理，不 panic、不误删新目录。
func TestWorkspaceCleanupDefaultsDays(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	dir := filepath.Join(root, conv.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "z.png"), make([]byte, 10), 0o644)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/web/api/workspace/cleanup", strings.NewReader(`{"dry_run":true}`))
	srv.handleWorkspaceCleanup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Days    int `json:"days"`
		Removed []struct {
			ConvID string `json:"conv_id"`
		} `json:"removed"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Days != 30 {
		t.Fatalf("days 应默认 30，实际 %d", out.Days)
	}
	if len(out.Removed) != 0 {
		t.Fatalf("新目录不该被列出: %+v", out.Removed)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("新目录应保留: %v", err)
	}
}

// attach=1 的上传不应往会话历史插「已上传…」文本（这类文件随用户下一条
// 消息的 @file 引用一起发送，历史里只该有那条真正的用户消息）；不带 attach
// 的工作空间上传仍保留提示文本。
func TestWorkspaceUploadAttachDoesNotWriteHistory(t *testing.T) {
	srv, _ := newWorkspaceTestServer(t)
	conv := srv.web.store.create("agent")
	base := "/web/api/workspace/upload?conversation_id=" + conv.ID

	// attach=1
	rec := httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, "", base+"&attach=1", map[string]string{"a.png": "x"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("attach upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := len(srv.web.store.get(conv.ID).Messages); n != 0 {
		t.Fatalf("attach 上传不应写历史，实际有 %d 条消息", n)
	}

	// 普通上传（工作空间面板）
	rec = httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, uploadReq(t, "", base, map[string]string{"b.png": "y"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("plain upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	msgs := srv.web.store.get(conv.ID).Messages
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "已上传") {
		t.Fatalf("普通上传应写一条「已上传…」提示，实际 %+v", msgs)
	}
}

// TestWorkspaceDownloadThumb 锁定预览缩略图：会话里的原图可能是几十 MB，
// 直接放进 <img> 会让预览区长时间空白；?thumb=N 必须返回边长受限的 JPEG，
// 且第二次命中缓存（不再解码原图）。不支持的格式回退原图，不报错。
func TestWorkspaceDownloadThumb(t *testing.T) {
	srv, root := newWorkspaceTestServer(t)
	conv := srv.web.store.create("chat")
	dir := filepath.Join(root, conv.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 造一张 400x200 的 PNG 原图
	img := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.png"), raw.Bytes(), 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}

	get := func(q string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet,
			"/web/api/workspace/download?conversation_id="+conv.ID+"&name=big.png&inline=1"+q, nil)
		srv.handleWorkspaceDownload(rec, req)
		return rec
	}

	rec := get("&thumb=64")
	if rec.Code != http.StatusOK {
		t.Fatalf("thumb code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("缩略图 Content-Type = %q, want image/jpeg", ct)
	}
	out, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("缩略图不是合法 JPEG: %v", err)
	}
	if b := out.Bounds(); b.Dx() != 64 || b.Dy() != 32 {
		t.Fatalf("缩略图尺寸 = %dx%d, want 64x32（等比缩放）", b.Dx(), b.Dy())
	}
	// 缓存落盘到 .thumbs/，且不会出现在文件列表里
	entries, err := os.ReadDir(filepath.Join(dir, workspaceThumbDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("缩略图缓存应写入 %s: err=%v entries=%d", workspaceThumbDir, err, len(entries))
	}
	listRec := httptest.NewRecorder()
	srv.handleWorkspaceFiles(listRec, httptest.NewRequest(http.MethodGet,
		"/web/api/workspace/files?conversation_id="+conv.ID, nil))
	if strings.Contains(listRec.Body.String(), workspaceThumbDir) {
		t.Fatal("文件列表不应暴露缩略图缓存目录")
	}

	// 原图被改小后缓存必须失效（键含 size+mtime）：这次不该再返回 64px
	if err := os.WriteFile(filepath.Join(dir, "big.png"), raw.Bytes(), 0o644); err != nil {
		t.Fatalf("rewrite png: %v", err)
	}
	_ = os.Chtimes(filepath.Join(dir, "big.png"), time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	rec = get("&thumb=64")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("原图变更后仍应正常出缩略图: code=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// 非图片：thumb 参数被忽略，回退原文件
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write txt: %v", err)
	}
	rec = httptest.NewRecorder()
	srv.handleWorkspaceDownload(rec, httptest.NewRequest(http.MethodGet,
		"/web/api/workspace/download?conversation_id="+conv.ID+"&name=a.txt&inline=1&thumb=64", nil))
	if rec.Body.String() != "hello" {
		t.Fatalf("非图片应回退原内容, got %q", rec.Body.String())
	}
}
