package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// TestConversationPaging 验证 /web/api/conversation 的历史分页：
// 默认（不带 limit）全量兼容；带 limit 只回最近一批；offset 往前翻；has_more/total 正确。
func TestConversationPaging(t *testing.T) {
	srv, ts, cookies := toolPluginServer(t)
	defer ts.Close()
	c := srv.web.store.create("agent")
	// 造 120 条消息，内容为 m0..m119，便于断言顺序。
	for i := 0; i < 120; i++ {
		srv.web.store.appendMsg(c.ID, ConvMsgUser(fmt.Sprintf("m%d", i)))
	}

	// 1) 不带 limit：全量（兼容旧前端/既有测试）
	{
		res := getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID, cookies)
		if res.code != http.StatusOK {
			t.Fatalf("full code=%d %s", res.code, res.body)
		}
		var out struct {
			Conversation struct {
				Messages []convMessage `json:"messages"`
			} `json:"conversation"`
		}
		if err := json.Unmarshal([]byte(res.body), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Conversation.Messages) != 120 {
			t.Fatalf("full want 120 got %d", len(out.Conversation.Messages))
		}
	}

	// 2) 最近 50 条：应为 m70..m119，total=120，has_more=true
	var page struct {
		Conversation struct {
			Messages []convMessage `json:"messages"`
		} `json:"conversation"`
		Total   int  `json:"total"`
		HasMore bool `json:"has_more"`
	}
	{
		res := getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50", cookies)
		if res.code != http.StatusOK {
			t.Fatalf("page0 code=%d %s", res.code, res.body)
		}
		if err := json.Unmarshal([]byte(res.body), &page); err != nil {
			t.Fatal(err)
		}
		if page.Total != 120 || !page.HasMore {
			t.Fatalf("page0 total=%d has_more=%v, want 120/true", page.Total, page.HasMore)
		}
		msgs := page.Conversation.Messages
		if len(msgs) != 50 || msgs[0].Content != "m70" || msgs[49].Content != "m119" {
			t.Fatalf("page0 want m70..m119(50), got len=%d first=%q last=%q", len(msgs), msgs[0].Content, msgs[len(msgs)-1].Content)
		}
	}

	// 3) offset=50：再往前 50 条，应为 m20..m69，has_more=true
	{
		res := getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50&offset=50", cookies)
		if res.code != http.StatusOK {
			t.Fatalf("page1 code=%d %s", res.code, res.body)
		}
		var out struct {
			Conversation struct {
				Messages []convMessage `json:"messages"`
			} `json:"conversation"`
			Total   int  `json:"total"`
			HasMore bool `json:"has_more"`
		}
		if err := json.Unmarshal([]byte(res.body), &out); err != nil {
			t.Fatal(err)
		}
		msgs := out.Conversation.Messages
		if len(msgs) != 50 || msgs[0].Content != "m20" || msgs[49].Content != "m69" || !out.HasMore {
			t.Fatalf("page1 want m20..m69 has_more=true, got len=%d first=%q last=%q more=%v", len(msgs), msgs[0].Content, msgs[len(msgs)-1].Content, out.HasMore)
		}
	}

	// 4) offset=100：剩余 m0..m19，has_more=false
	{
		res := getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50&offset=100", cookies)
		var out struct {
			Conversation struct {
				Messages []convMessage `json:"messages"`
			} `json:"conversation"`
			HasMore bool `json:"has_more"`
		}
		if err := json.Unmarshal([]byte(res.body), &out); err != nil {
			t.Fatal(err)
		}
		msgs := out.Conversation.Messages
		if len(msgs) != 20 || msgs[0].Content != "m0" || msgs[19].Content != "m19" || out.HasMore {
			t.Fatalf("page2 want m0..m19 has_more=false, got len=%d first=%q last=%q more=%v", len(msgs), msgs[0].Content, msgs[len(msgs)-1].Content, out.HasMore)
		}
	}

	// 5) before 锚点：绝对索引，新增消息后锚点不变
	{
		// 先取 before=70 的一批（应为 m20..m69）
		res := getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50&before=70", cookies)
		var out struct {
			Conversation struct {
				Messages []convMessage `json:"messages"`
			} `json:"conversation"`
			NextBefore int `json:"next_before"`
		}
		if err := json.Unmarshal([]byte(res.body), &out); err != nil {
			t.Fatal(err)
		}
		msgs := out.Conversation.Messages
		if len(msgs) != 50 || msgs[0].Content != "m20" || msgs[49].Content != "m69" || out.NextBefore != 20 {
			t.Fatalf("before=70 want m20..m69 next_before=20, got len=%d first=%q last=%q nb=%d", len(msgs), msgs[0].Content, msgs[len(msgs)-1].Content, out.NextBefore)
		}
		// 新增 3 条消息后，第二次用 before=70 仍应拿到同一批（锚点不受尾部新增影响）
		for i := 120; i < 123; i++ {
			srv.web.store.appendMsg(c.ID, ConvMsgUser(fmt.Sprintf("m%d", i)))
		}
		res = getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50&before=70", cookies)
		out = struct {
			Conversation struct {
				Messages []convMessage `json:"messages"`
			} `json:"conversation"`
			NextBefore int `json:"next_before"`
		}{}
		if err := json.Unmarshal([]byte(res.body), &out); err != nil {
			t.Fatal(err)
		}
		msgs = out.Conversation.Messages
		if len(msgs) != 50 || msgs[0].Content != "m20" || msgs[49].Content != "m69" {
			t.Fatalf("after append, before=70 changed: first=%q last=%q", msgs[0].Content, msgs[len(msgs)-1].Content)
		}
	}

	// 6) 非法参数
	{
		res := getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=abc", cookies)
		if res.code != http.StatusBadRequest {
			t.Fatalf("invalid limit code=%d want 400", res.code)
		}
		res = getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50&offset=-1", cookies)
		if res.code != http.StatusBadRequest {
			t.Fatalf("invalid offset code=%d want 400", res.code)
		}
		res = getConvWithCookies(t, ts.URL+"/web/api/conversation?id="+c.ID+"&limit=50&before=-1", cookies)
		if res.code != http.StatusBadRequest {
			t.Fatalf("invalid before code=%d want 400", res.code)
		}
	}
}

// ConvMsgUser 造一条 user 文本消息（测试辅助）。
func ConvMsgUser(content string) convMessage {
	return convMessage{Role: "user", Content: content}
}
