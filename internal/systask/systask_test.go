package systask

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseTaskBook(t *testing.T) {
	body := "---\nname: daily-report\nschedule: daily 09:00\nworkdir: ~/work\nenabled: false\n---\n请生成日报。\n"
	tb, err := ParseTaskBook("/tmp/daily-report.md", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if tb.Name != "daily-report" || tb.Workdir == "" || tb.Enabled || tb.Prompt != "请生成日报。" {
		t.Fatalf("unexpected: %+v", tb)
	}
	if tb.Spec.Kind != "daily" || tb.Spec.Hour != 9 || tb.Spec.Minute != 0 {
		t.Fatalf("spec: %+v", tb.Spec)
	}
}

func TestParseTaskBookDefaultsNameFromFile(t *testing.T) {
	tb, err := ParseTaskBook("/tmp/nightly.md", []byte("---\nschedule: every 10m\n---\ndo it\n"))
	if err != nil {
		t.Fatal(err)
	}
	if tb.Name != "nightly" || !tb.Enabled {
		t.Fatalf("unexpected: %+v", tb)
	}
}

func TestParseTaskBookErrors(t *testing.T) {
	cases := []string{
		"---\nschedule: daily 09:00\n---\n",
		"---\nname: x\n---\nbody",
		"---\nname: bad name\nschedule: daily 09:00\n---\nbody",
		"---\nname: x\nschedule: nonsense\n---\nbody",
		"---\nname: x\nschedule: daily 09:00\n",
	}
	for _, c := range cases {
		if _, err := ParseTaskBook("/tmp/x.md", []byte(c)); err == nil {
			t.Fatalf("expected error for %q", c)
		}
	}
}

func TestParseSpecAndCron(t *testing.T) {
	cases := []struct {
		in   string
		cron string
		kind string
	}{
		{"every 5m", "*/5 * * * *", "minute"},
		{"every 2h", "0 */2 * * *", "hourly"},
		{"daily 09:30", "30 9 * * *", "daily"},
		{"weekly mon,wed 08:05", "5 8 * * MON,WED", "weekly"},
		{"monthly 1 00:00", "0 0 1 * *", "monthly"},
		{"0 9 * * 1-5", "0 9 * * 1-5", "cron"},
		{"@daily", "0 0 * * *", "daily"},
	}
	for _, c := range cases {
		s, err := ParseSpec(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if s.Kind != c.kind || s.CronExpr() != c.cron {
			t.Fatalf("%s => kind=%s cron=%q, want %s %q", c.in, s.Kind, s.CronExpr(), c.kind, c.cron)
		}
	}
	if _, err := ParseSpec("every 90m"); err == nil {
		t.Fatal("expected error for every 90m")
	}
	if _, err := ParseSpec("61 * * * *"); err == nil {
		t.Fatal("expected error for minute 61")
	}
}

func TestWindowsScheduleArgs(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"every 15m", "/SC MINUTE /MO 15"},
		{"daily 09:30", "/SC DAILY /ST 09:30"},
		{"weekly mon,wed 08:05", "/SC WEEKLY /D MON,WED /ST 08:05"},
		{"monthly 1 00:00", "/SC MONTHLY /D 1 /ST 00:00"},
		{"30 9 * * *", "/SC DAILY /ST 09:30"},
		{"0 9 * * 1-5", ""},
	}
	for _, c := range cases {
		s, err := ParseSpec(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		args, err := s.WindowsScheduleArgs()
		if c.want == "" {
			if err == nil {
				t.Fatalf("%s: expected unsupported error, got %v", c.in, args)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if got := strings.Join(args, " "); got != c.want {
			t.Fatalf("%s => %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCronBlockUpsertRemove(t *testing.T) {
	base := "MAILTO=root\n0 1 * * * /usr/bin/backup\n"
	got := upsertCronBlock(base, "daily-report", "0 9 * * *", "/bin/mizar -taskbook '/b.md'")
	if !strings.Contains(got, "MAILTO=root") || !strings.Contains(got, "0 9 * * *") {
		t.Fatalf("upsert lost content: %q", got)
	}
	entries := parseCronBlocks(got)
	if len(entries) != 1 || entries[0].Name != "daily-report" || entries[0].Schedule != "0 9 * * *" {
		t.Fatalf("parse blocks: %+v", entries)
	}
	// cron 中的 % 必须转义
	escaped := upsertCronBlock("", "pct", "0 1 * * *", "echo 100%")
	if !strings.Contains(escaped, "100\\%") {
		t.Fatalf("percent not escaped: %q", escaped)
	}
	// 重复注册应覆盖而不是追加
	got2 := upsertCronBlock(got, "daily-report", "30 8 * * *", "/bin/mizar -taskbook '/b.md'")
	if strings.Count(got2, "mizar-task:daily-report >>>") != 1 || !strings.Contains(got2, "30 8 * * *") {
		t.Fatalf("upsert duplicated: %q", got2)
	}
	removed, changed := removeCronBlock(got2, "daily-report")
	if !changed || strings.Contains(removed, "daily-report") || !strings.Contains(removed, "backup") {
		t.Fatalf("remove failed: %q", removed)
	}
	if _, changed := removeCronBlock(removed, "daily-report"); changed {
		t.Fatal("remove of absent block must not report change")
	}
}

func TestRunStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	r, err := BeginRun("demo", "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != StatusRunning {
		t.Fatalf("status: %s", r.Status)
	}
	trace := []TraceItem{{Tool: "bash", Args: "ls", Result: "ok"}}
	if err := FinishRun(r, "done", trace, nil); err != nil {
		t.Fatal(err)
	}
	runs, err := ListRuns("demo", 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("list: %v %d", err, len(runs))
	}
	if runs[0].Status != StatusOK || runs[0].Reply != "done" || runs[0].SessionID != "sess-1" {
		t.Fatalf("run: %+v", runs[0])
	}
	if runs[0].FinishedAt.Before(runs[0].StartedAt) {
		t.Fatal("bad timestamps")
	}
	// 文件应当落盘
	files, _ := filepath.Glob(filepath.Join(home, ".mizar", "taskruns", "demo", "*.json"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	if _, err := os.Stat(filepath.Join(home, ".mizar", "taskruns", "demo", "missing.json")); !os.IsNotExist(err) {
		t.Fatal("unexpected file")
	}
	_ = time.Now
}

func TestRenderOverview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tb := &TaskBook{Name: "x", Spec: Spec{Kind: "daily", Hour: 9}, Enabled: true}
	out := RenderOverview([]*TaskBook{tb}, map[string]bool{"x": true})
	if !strings.Contains(out, "已注册") || !strings.Contains(out, "每天 09:00") {
		t.Fatalf("overview: %s", out)
	}
}
