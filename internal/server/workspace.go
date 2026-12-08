package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime"
	"mizar/internal/agent"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "image/gif"
	_ "image/png"
)

// ============================================================================
// Web UI 工作空间：浏览器上传的文件按会话落到服务器磁盘的
// <workspace_root>/<convID>/；Agent 的工作目录不受它限制（继承进程 WorkDir），
// 上传文件以绝对路径引用访问。
// 根目录默认 ~/.mizar/workspaces/（开箱可用），可在设置里改成别的绝对路径。
// ============================================================================

const (
	// workspaceMaxUploadTotal 单次上传请求体上限（多文件合计）。
	workspaceMaxUploadTotal = 100 << 20
	// workspaceMaxFileBytes 单文件上限。
	workspaceMaxFileBytes = 50 << 20
	// workspaceThumbDir 预览缩略图缓存目录（位于会话工作空间内，列表接口不展示目录）。
	workspaceThumbDir = ".thumbs"
)

// defaultWorkspaceRoot 默认工作空间根目录（跟随 HOME，测试可用临时 HOME 隔离）。
func defaultWorkspaceRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(os.TempDir(), "mizar-workspaces")
	}
	return filepath.Join(home, ".mizar", "workspaces")
}

// workspaceRoot 返回当前生效的工作空间根目录（配置值或默认值）。
func (s *Server) workspaceRoot() string {
	if s != nil && s.web != nil && s.web.store != nil {
		if v := strings.TrimSpace(s.web.store.getSettings().WorkspaceRoot); v != "" {
			if abs, err := filepath.Abs(v); err == nil {
				return abs
			}
			return v
		}
	}
	return defaultWorkspaceRoot()
}

// validateWorkspaceRoot 校验并规范化用户设置的根目录。
// 只接受绝对路径，拒绝系统敏感目录，并尝试创建目录确认可写。
func validateWorkspaceRoot(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil // 空 = 用默认值
	}
	if !filepath.IsAbs(p) {
		return "", errors.New("工作空间根目录必须是绝对路径")
	}
	abs := filepath.Clean(p)
	if abs == string(os.PathSeparator) || abs == "." {
		return "", errors.New("不能把文件系统根目录作为工作空间")
	}
	// 拒绝明显的系统目录，避免误把上传文件写进系统路径（只做前缀判断）。
	lower := strings.ToLower(abs)
	for _, bad := range []string{"/etc", "/usr", "/bin", "/sbin", "/boot", "/dev", "/proc", "/sys", "c:\\windows"} {
		if lower == bad || strings.HasPrefix(lower, bad+string(os.PathSeparator)) || strings.HasPrefix(lower, bad+"\\") {
			return "", fmt.Errorf("不能使用系统目录 %s 作为工作空间", bad)
		}
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", fmt.Errorf("无法创建目录：%w", err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("该路径不是目录")
	}
	return abs, nil
}

// validConvID 会话 id 白名单（生成的 id 是 c+数字+hex，天然符合）。
func validConvID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// looksLikeConvID 判断目录名是否「像 mizar 生成的会话 ID」：
// 形如 c20261207184708 36eb5bb9（"c" + 14 位时间 + 十六进制随机串，见 webstore.newConv）。
//
// 为什么清理/统计要用它而不是 validConvID：validConvID 只挡非法字符，
// 用户手工放在工作空间根目录里的 photos/、notes/ 也能通过；若照它清理，
// 会把用户的私人目录当"会话工作空间"删掉。这里要求严格的 ID 形态，宁可漏统计。
func looksLikeConvID(id string) bool {
	if len(id) < 15 || len(id) > 64 || id[0] != 'c' {
		return false
	}
	for i := 1; i <= 14; i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	for i := 15; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// convWorkspaceDir 返回会话工作空间目录（不做存在性检查）。
func (s *Server) convWorkspaceDir(convID string) (string, error) {
	if !validConvID(convID) {
		return "", errors.New("非法的会话 id")
	}
	root := filepath.Clean(s.workspaceRoot())
	dir := filepath.Join(root, convID)
	if dir != root && !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
		return "", errors.New("会话目录越界")
	}
	return dir, nil
}

// safeFileName 净化上传文件名：只取基名，拒绝空/./.. 与控制字符。
func safeFileName(name string) (string, error) {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	base := filepath.Base(name)
	if base == "" || base == "." || base == ".." || name == "/" {
		return "", errors.New("非法文件名")
	}
	if strings.ContainsRune(base, 0) || len(base) > 255 {
		return "", errors.New("非法文件名")
	}
	return base, nil
}

// removeConvWorkspace 删除会话时联动清理其工作空间目录。
// 只删 <root>/<convID> 单层目录，删前校验 convID 合法且路径在 root 内。
func (s *Server) removeConvWorkspace(convID string) {
	dir, err := s.convWorkspaceDir(convID)
	if err != nil {
		return
	}
	root := filepath.Clean(s.workspaceRoot())
	if dir == root || !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
		return
	}
	_ = os.RemoveAll(dir)
}

// handleWorkspaceRoot GET /web/api/workspace/root → 当前生效根目录。
func (s *Server) handleWorkspaceRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	root := s.workspaceRoot()
	writeJSON(w, http.StatusOK, map[string]any{
		"root":       root,
		"default":    defaultWorkspaceRoot(),
		"is_default": root == defaultWorkspaceRoot(),
	})
}

// handleWorkspaceFiles GET /web/api/workspace/files?conversation_id= → 列文件。
func (s *Server) handleWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	convID := r.URL.Query().Get("conversation_id")
	if s.web.store.get(convID) == nil {
		errJSON(w, http.StatusNotFound, "会话不存在")
		return
	}
	dir, err := s.convWorkspaceDir(convID)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	files := []map[string]any{}
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".upload-") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		files = append(files, map[string]any{
			"name": e.Name(), "size": info.Size(), "mod": info.ModTime().Format("2006-01-02T15:04:05Z07:00"),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files, "root": dir})
}

// handleWorkspaceUpload POST multipart: conversation_id（query 或首个字段）+ file 多份。
// 流式落盘，不整份读进内存；同名覆盖；临时文件 + 原子 rename。
func (s *Server) handleWorkspaceUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, workspaceMaxUploadTotal)
	mr, err := r.MultipartReader()
	if err != nil {
		errJSON(w, http.StatusBadRequest, "需要 multipart/form-data")
		return
	}
	convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	// attach=1：本次上传是「附加到当前待发消息」用（粘贴/拖入/📎 附件），
	// 文件落盘后不在会话历史里插「已上传…」文本——用户会把 @file 引用随自己的
	// 文字一起发出，历史只该有那条真正的用户消息。工作空间面板的普通上传
	// （不带 attach）保持原语义：插一条 notice 让模型下轮知道有这些文件。
	attachQ := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("attach")))
	attach := attachQ == "1" || attachQ == "true" || attachQ == "on" || attachQ == "yes"
	if convID != "" && s.web.store.get(convID) == nil {
		errJSON(w, http.StatusNotFound, "会话不存在")
		return
	}
	dir := ""
	if convID != "" {
		if dir, err = s.convWorkspaceDir(convID); err != nil {
			errJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if err = os.MkdirAll(dir, 0o755); err != nil {
			errJSON(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	var saved []map[string]any
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			errJSON(w, http.StatusBadRequest, "读取上传内容失败："+perr.Error())
			return
		}
		formName := part.FormName()
		if formName == "conversation_id" {
			b, _ := io.ReadAll(io.LimitReader(part, 256))
			part.Close()
			if convID == "" {
				convID = strings.TrimSpace(string(b))
				if s.web.store.get(convID) == nil {
					errJSON(w, http.StatusNotFound, "会话不存在")
					return
				}
				if dir, err = s.convWorkspaceDir(convID); err != nil {
					errJSON(w, http.StatusBadRequest, err.Error())
					return
				}
				if err = os.MkdirAll(dir, 0o755); err != nil {
					errJSON(w, http.StatusInternalServerError, err.Error())
					return
				}
			}
			continue
		}
		if formName != "file" {
			part.Close()
			continue
		}
		if dir == "" {
			part.Close()
			errJSON(w, http.StatusBadRequest, "缺少 conversation_id")
			return
		}
		base, ferr := safeFileName(part.FileName())
		if ferr != nil {
			part.Close()
			errJSON(w, http.StatusBadRequest, ferr.Error())
			return
		}
		dst := filepath.Join(dir, base)
		if filepath.Dir(dst) != filepath.Clean(dir) {
			part.Close()
			errJSON(w, http.StatusBadRequest, "非法文件名")
			return
		}
		// 拒绝覆盖软链：避免借已有软链把内容写到目录外。
		if fi, lerr := os.Lstat(dst); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			part.Close()
			errJSON(w, http.StatusBadRequest, "目标文件是软链，已拒绝覆盖")
			return
		}
		n, serr := writeUploadPart(dir, dst, part)
		part.Close()
		if serr != nil {
			errJSON(w, http.StatusBadRequest, serr.Error())
			return
		}
		// path 给前端做「随消息一起发送」的引用（@file:<abs>）：模型据路径调 read/
		// image_describe 处理。工作空间根目录始终是绝对路径，dst 可直接下发。
		saved = append(saved, map[string]any{"name": base, "saved_as": base, "size": n, "path": dst})
	}
	if len(saved) == 0 {
		errJSON(w, http.StatusBadRequest, "没有收到文件")
		return
	}
	// 往会话里插一条普通文本，让模型下一轮知道工作空间里有这些文件。
	// attach 上传不插（见上：这类文件会随用户下一条消息的 @file 引用一起发送）。
	names := make([]string, 0, len(saved))
	for _, f := range saved {
		names = append(names, fmt.Sprintf("%v", f["name"]))
	}
	notice := "已上传 " + strings.Join(names, "、") + " 到本会话工作空间"
	if len(notice) > 300 {
		notice = notice[:300] + "…"
	}
	if !attach {
		// touchTitle=false：上传提示不能抢走「新会话」的标题（首条真实提问才该成为标题）。
		s.web.store.appendMsgRaw(convID, convMessage{Role: "user", Content: notice}, false)
	}
	// image_vision：read 工具能否把图片作为视觉附件回传（config image_read=true）。
	// 前端据此提示用户「贴了图但模型看不了」，否则会得到「图片内容读不出来」的困惑。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "files": saved, "notice": notice,
		"image_vision": agent.ImageVisionEnabled(),
	})
}

// writeUploadPart 把一份 multipart 文件写到 dst（同目录临时文件 + 原子 rename）。
// 返回写入字节数。超过单文件上限直接报错并清理临时文件。
func writeUploadPart(dir, dst string, part io.Reader) (int64, error) {
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpName) }
	n, err := io.Copy(tmp, io.LimitReader(part, workspaceMaxFileBytes+1))
	if err != nil {
		cleanup()
		return 0, err
	}
	if n > workspaceMaxFileBytes {
		cleanup()
		return 0, fmt.Errorf("单个文件超过 %dMB 上限", workspaceMaxFileBytes>>20)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	_ = os.Chmod(tmpName, 0o644)
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	return n, nil
}

// handleWorkspaceDownload GET ?conversation_id=&name= → 下载单文件。
func (s *Server) handleWorkspaceDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	dir, name, err := s.workspaceTarget(r)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	full := filepath.Join(dir, name)
	fi, err := os.Lstat(full)
	if err != nil || !fi.Mode().IsRegular() {
		errJSON(w, http.StatusNotFound, "文件不存在")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	// ?thumb=N：直接给预览用的缩略图（最长边 ≤ N 的 JPEG）。
	// 手机原图动辄 20MB+，放进 <img> 会让预览区长时间空白/卡死——
	// 会话气泡里的小图必须走缩略图，点开大图才下载原图。
	if q := strings.TrimSpace(r.URL.Query().Get("thumb")); q != "" {
		if maxEdge, cerr := strconv.Atoi(q); cerr == nil {
			if serveWorkspaceThumb(w, dir, name, full, fi, maxEdge) {
				return
			}
		}
	}
	ct := mime.TypeByExtension(filepath.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	// 默认下载（attachment）；?inline=1 供 <img>/<video> 直接预览（如已附加图片缩略图），
	// 否则浏览器会把 attachment 当下载处理，预览区显示裂图。
	if r.URL.Query().Get("inline") == "" {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+urlPathEscape(name))
	} else {
		w.Header().Set("Content-Disposition", "inline")
	}
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// handleWorkspaceDelete DELETE ?conversation_id=&name= → 删单文件。
func (s *Server) handleWorkspaceDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	dir, name, err := s.workspaceTarget(r)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	full := filepath.Join(dir, name)
	fi, err := os.Lstat(full)
	if err != nil {
		errJSON(w, http.StatusNotFound, "文件不存在")
		return
	}
	if !fi.Mode().IsRegular() {
		errJSON(w, http.StatusBadRequest, "只能删除普通文件")
		return
	}
	if err := os.Remove(full); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// workspaceTarget 解析并校验 conversation_id + name，返回会话目录与净化后的文件名。
func (s *Server) workspaceTarget(r *http.Request) (string, string, error) {
	convID := r.URL.Query().Get("conversation_id")
	if s.web.store.get(convID) == nil {
		return "", "", errors.New("会话不存在")
	}
	dir, err := s.convWorkspaceDir(convID)
	if err != nil {
		return "", "", err
	}
	name, err := safeFileName(r.URL.Query().Get("name"))
	if err != nil {
		return "", "", err
	}
	return dir, name, nil
}

// urlPathEscape 对下载文件名做 RFC 3986 编码（保留常见安全字符）。
func urlPathEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// ============================================================================
// 工作空间占用统计与清理
//
// 背景：粘贴的图片按会话落在 <root>/<会话ID>/，删会话会级联清理，但「不删的
// 旧会话」会一直占着磁盘。这里提供两件事：
//   - usage：显示总占用 / 每个会话占用 / 最后活跃时间（只读，随时可看）
//   - cleanup：按「最后活跃早于 N 天」列出候选（dry_run）或真正删除
//
// 安全约束（都不可回退，宁可保守）：
//   - 只处理 <root> 下的一层 <convID> 目录，绝不递归到 root 之上、不碰 root 本身
//   - 正在运行的会话目录一律跳过（它可能正被 Agent 当 cwd 用）
//   - 必须先 dry_run 预览，前端把清单交给用户确认后才真删
// ============================================================================

// workspaceDirInfo 单个会话目录的占用与活跃时间。
type workspaceDirInfo struct {
	ConvID   string `json:"conv_id"`
	Bytes    int64  `json:"bytes"`
	Files    int    `json:"files"`
	LastMod  int64  `json:"last_mod"`  // 目录内文件的最大 mtime（Unix 秒）
	ConvLive bool   `json:"conv_live"` // 该会话是否仍存在于会话存储
	Running  bool   `json:"running"`   // 该会话当前是否有活跃任务
	AgeDays  int    `json:"age_days"`  // 距今天数（按 LastMod）
}

// scanWorkspaceDirs 扫描 root 下所有会话目录，返回每个目录的占用与活跃时间。
//
// 「最后活跃」取目录内所有文件 mtime 的最大值，而不是目录自身 mtime：
// 目录 mtime 只反映「目录项变动」（新增/删除文件），修改已有文件不改它；
// 取文件最大值更接近用户实际使用时间。
func (s *Server) scanWorkspaceDirs() []workspaceDirInfo {
	root := filepath.Clean(s.workspaceRoot())
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	now := time.Now()
	var out []workspaceDirInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		convID := e.Name()
		if !looksLikeConvID(convID) {
			continue // 非会话目录（用户手工放的 photos/ notes/ 等）不参与统计与清理
		}
		dir := filepath.Join(root, convID)
		if !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
			continue
		}
		info := workspaceDirInfo{ConvID: convID}
		var maxMod time.Time
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return nil
			}
			fi, ferr := d.Info()
			if ferr != nil {
				return nil
			}
			info.Files++
			info.Bytes += fi.Size()
			if mt := fi.ModTime(); mt.After(maxMod) {
				maxMod = mt
			}
			return nil
		})
		if maxMod.IsZero() {
			// 空目录：退回目录自身 mtime，避免显示成 1970
			if fi, serr := os.Stat(dir); serr == nil {
				maxMod = fi.ModTime()
			}
		}
		info.LastMod = maxMod.Unix()
		info.AgeDays = int(now.Sub(maxMod).Hours() / 24)
		info.ConvLive = s.web.store.exists(convID)
		info.Running = s.runLiveFor(convID)
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	return out
}

// handleWorkspaceUsage GET /web/api/workspace/usage
// → { root, total_bytes, dir_count, dirs: [...] }
func (s *Server) handleWorkspaceUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	dirs := s.scanWorkspaceDirs()
	if dirs == nil {
		dirs = []workspaceDirInfo{}
	}
	var total int64
	var files int
	for _, d := range dirs {
		total += d.Bytes
		files += d.Files
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"root":        s.workspaceRoot(),
		"total_bytes": total,
		"file_count":  files,
		"dir_count":   len(dirs),
		"dirs":        dirs,
	})
}

// handleWorkspaceCleanup POST /web/api/workspace/cleanup
// body { days: 30, dry_run: true|false }
// → { ok, dry_run, days, removed:[{conv_id,bytes}], skipped_running:[], freed_bytes }
//
// 规则：删除「最后活跃早于 days 天」的会话目录。dry_run=true 只列清单不删，
// 前端必须先用它给用户确认（删除不可恢复）。
func (s *Server) handleWorkspaceCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Days   int  `json:"days"`
		DryRun bool `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid json")
		return
	}
	days := body.Days
	if days < 1 {
		days = 30
	}
	if days < 1 {
		errJSON(w, http.StatusBadRequest, "days 必须 >= 1")
		return
	}
	root := filepath.Clean(s.workspaceRoot())
	removed := []map[string]any{}
	skipped := []map[string]any{}
	var freed int64
	for _, d := range s.scanWorkspaceDirs() {
		if d.AgeDays < days {
			continue
		}
		if d.Running {
			skipped = append(skipped, map[string]any{"conv_id": d.ConvID, "reason": "任务运行中"})
			continue
		}
		// 二次校验路径，防越界删除
		dir := filepath.Join(root, d.ConvID)
		if !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
			skipped = append(skipped, map[string]any{"conv_id": d.ConvID, "reason": "路径异常"})
			continue
		}
		if !body.DryRun {
			if err := os.RemoveAll(dir); err != nil {
				skipped = append(skipped, map[string]any{"conv_id": d.ConvID, "reason": err.Error()})
				continue
			}
		}
		removed = append(removed, map[string]any{
			"conv_id":   d.ConvID,
			"bytes":     d.Bytes,
			"age_days":  d.AgeDays,
			"conv_live": d.ConvLive,
		})
		freed += d.Bytes
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"dry_run":     body.DryRun,
		"days":        days,
		"removed":     removed,
		"skipped":     skipped,
		"freed_bytes": freed,
	})
}

// serveWorkspaceThumb 尝试以缩略图方式响应；返回 true 表示已写出响应，
// 调用方不必再发送原图。不支持的格式（webp/bmp 等标准库不解码的）或解码失败
// 一律返回 false，由调用方回退到原图——预览退化但不报错。
// 结果缓存在 <dir>/.thumbs/（文件列表接口只列普通文件，且跳过目录，不会外露）：
// 缓存键包含 mtime 与大小，原图被覆盖后自动失效，无需清理逻辑。
func serveWorkspaceThumb(w http.ResponseWriter, dir, name, full string, fi os.FileInfo, maxEdge int) bool {
	if maxEdge < 16 || maxEdge > 2048 {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif":
	default:
		return false
	}
	sum := sha256.Sum256([]byte(name))
	cacheName := fmt.Sprintf("%s.%d.%d.%d.jpg", hex.EncodeToString(sum[:6]), maxEdge, fi.Size(), fi.ModTime().UnixNano())
	cacheDir := filepath.Join(dir, workspaceThumbDir)
	cachePath := filepath.Join(cacheDir, cacheName)
	writeResp := func(b []byte) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Disposition", "inline")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		_, _ = w.Write(b)
	}
	if b, err := os.ReadFile(cachePath); err == nil {
		writeResp(b)
		return true
	}
	f, err := os.Open(full)
	if err != nil {
		return false
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		return false
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, scaleToMaxEdge(src, maxEdge), &jpeg.Options{Quality: 82}); err != nil {
		return false
	}
	if err := os.MkdirAll(cacheDir, 0o755); err == nil {
		if tmp, terr := os.CreateTemp(cacheDir, ".thumb-*"); terr == nil {
			if _, werr := tmp.Write(buf.Bytes()); werr == nil {
				_ = tmp.Close()
				_ = os.Rename(tmp.Name(), cachePath)
			} else {
				_ = tmp.Close()
				_ = os.Remove(tmp.Name())
			}
		}
	}
	writeResp(buf.Bytes())
	return true
}

// scaleToMaxEdge 等比缩放到最长边不超过 maxEdge（只缩不放）。
// 采样取「目标像素对应源区域」的均值：缩小场景质量足够，且不引入外部 resize 依赖。
func scaleToMaxEdge(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return src
	}
	nw, nh := sw, sh
	if sw >= sh {
		if sw <= maxEdge {
			return src
		}
		nw = maxEdge
		nh = sh * maxEdge / sw
	} else {
		if sh <= maxEdge {
			return src
		}
		nh = maxEdge
		nw = sw * maxEdge / sh
	}
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy0 := b.Min.Y + y*sh/nh
		sy1 := b.Min.Y + (y+1)*sh/nh
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		for x := 0; x < nw; x++ {
			sx0 := b.Min.X + x*sw/nw
			sx1 := b.Min.X + (x+1)*sw/nw
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			// 大区域按 4x4 采样上限抽样，避免超大原图退化成 O(n) 次逐像素读取。
			stepY, stepX := 1, 1
			if sy1-sy0 > 4 {
				stepY = (sy1 - sy0) / 4
			}
			if sx1-sx0 > 4 {
				stepX = (sx1 - sx0) / 4
			}
			var r, g, bl, a, n uint64
			for sy := sy0; sy < sy1; sy += stepY {
				for sx := sx0; sx < sx1; sx += stepX {
					c := color.RGBAModel.Convert(src.At(sx, sy)).(color.RGBA)
					r += uint64(c.R)
					g += uint64(c.G)
					bl += uint64(c.B)
					a += uint64(c.A)
					n++
				}
			}
			if n == 0 {
				continue
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i] = uint8(r / n)
			dst.Pix[i+1] = uint8(g / n)
			dst.Pix[i+2] = uint8(bl / n)
			dst.Pix[i+3] = uint8(a / n)
		}
	}
	return dst
}
