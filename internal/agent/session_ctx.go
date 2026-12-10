package agent

import (
	"context"
	"strings"
)

// 会话 id 的出站传递（2026-12-10）。
//
// # 为什么需要
//
// 网关（璇玑）按「会话」做前缀缓存亲和：同一个会话的连续请求应尽量打到
// 同一个上游账号，否则上游按实例隔离的 prompt cache 全部失效——实测在
// codebuddy 十账号轮转下，长会话命中率会在 99% ↔ 45% 之间来回锯齿，
// 单次成本相差 20 倍。
//
// 网关识别会话的方式：优先读下游客户端带来的会话头（x-conversation-id /
// x-session-id / x-session-affinity / session-id / session_id），没有再回退到
// 「system 内容 + 第一条 user 内容」派生。回退路径有两个硬伤：
//
//  1. **system 会变**：技能沉淀后 skm.LoadAll() 重载会改写 SkillsPrompt 段，
//     system 一变，派生出的会话 id 立刻漂移，网关把同一段对话认成新会话；
//  2. **Web 多会话可能撞车**：WebUI 多个会话共享同一份 system，
//     若首个 user 内容相同（比如都用一句「继续」），派生 id 会重合。
//
// 主动带上本地的会话 id 就没有这两个问题：它对一次会话恒定，且天然唯一。
//
// # 为什么走 context 而不是 Agent 字段 / OpenAI 字段
//
// WebUI 多会话并发时，`*llm.OpenAI` 实例是**共享**的（见 Agent.Clone 的注释），
// 任何存在客户端结构体上的可变字段都会被别的会话覆盖。Run 的 ctx 是每轮独占的，
// 把它挂上去才是真正「按会话」而不是「按进程」。

// sessionIDCtxKey 是会话 id 在 context 中的键（unexported 类型，避免与其它包冲突）。
type sessionIDCtxKey struct{}

// WithSessionID 把会话 id 挂到 context 上（Run 内部使用；空 id 原样返回）。
func WithSessionID(ctx context.Context, id string) context.Context {
	if ctx == nil || strings.TrimSpace(id) == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionIDCtxKey{}, strings.TrimSpace(id))
}

// SessionIDFromContext 读取 context 上的会话 id（无则返回空串）。
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(sessionIDCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// SessionIDForOutbound 选出用于出站请求头的会话 id（供子代理管理器继承）。
//
// 优先级：SessionUUID（所有入口都有，落盘文件名用的那个）→ ConvID（WebUI 内部会话 id）。
// 都为空时返回空串（此时不带头，网关回退到内容派生，行为与升级前一致）。
func (a *Agent) SessionIDForOutbound() string {
	if a == nil {
		return ""
	}
	// SessionIDFn 最优先：TUI 的 /session 切换、/fork 分叉会改当前会话 id，
	// 静态字段不会跟着变（同一进程内换成另一份会话，出站头必须是新的）。
	if a.SessionIDFn != nil {
		if id := strings.TrimSpace(a.SessionIDFn()); id != "" {
			return id
		}
	}
	if strings.TrimSpace(a.SessionUUID) != "" {
		return strings.TrimSpace(a.SessionUUID)
	}
	return strings.TrimSpace(a.ConvID)
}
