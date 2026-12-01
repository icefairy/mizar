package systask

import (
	"fmt"
	"strconv"
	"strings"
)

// Spec 规范化后的调度规则。所有写法最终都能渲染成 cron（Linux），
// 简单规则还能映射成 Windows 计划任务。
type Spec struct {
	Kind     string   // minute | hourly | daily | weekly | monthly | cron
	EveryMin int      // Kind=minute 时的间隔分钟
	Minute   int      // 0-59
	Hour     int      // 0-23
	Weekdays []string // MON..SUN（Kind=weekly）
	Day      int      // 1-31（Kind=monthly）
	Cron     string   // Kind=cron 时原样保留
}

var weekdayNames = map[string]string{
	"sun": "SUN", "sunday": "SUN", "0": "SUN", "7": "SUN",
	"mon": "MON", "monday": "MON", "1": "MON",
	"tue": "TUE", "tuesday": "TUE", "2": "TUE",
	"wed": "WED", "wednesday": "WED", "3": "WED",
	"thu": "THU", "thursday": "THU", "4": "THU",
	"fri": "FRI", "friday": "FRI", "5": "FRI",
	"sat": "SAT", "saturday": "SAT", "6": "SAT",
}

// ParseSpec 解析调度写法：
//
//	every 5m | every 2h
//	daily 09:00
//	weekly mon,wed 09:00
//	monthly 1 09:00
//	0 9 * * *        （标准 5 段 cron）
//	@hourly @daily @weekly @monthly
func ParseSpec(raw string) (Spec, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Spec{}, fmt.Errorf("schedule 为空")
	}
	lower := strings.ToLower(s)
	switch lower {
	case "@hourly":
		return Spec{Kind: "hourly", Minute: 0}, nil
	case "@daily", "@midnight":
		return Spec{Kind: "daily"}, nil
	case "@weekly":
		return Spec{Kind: "weekly", Weekdays: []string{"SUN"}}, nil
	case "@monthly":
		return Spec{Kind: "monthly", Day: 1}, nil
	}
	fields := strings.Fields(lower)
	if len(fields) == 5 {
		for i, f := range fields {
			min, max := 0, 59
			switch i {
			case 1:
				max = 23
			case 2:
				min, max = 1, 31
			case 3:
				min, max = 1, 12
			case 4:
				max = 7
			}
			if err := validateCronField(f, min, max); err != nil {
				return Spec{}, fmt.Errorf("cron 第 %d 段 %q 非法: %w", i+1, f, err)
			}
		}
		return Spec{Kind: "cron", Cron: strings.Join(fields, " ")}, nil
	}
	if len(fields) == 2 && fields[0] == "every" {
		n, err := parseEvery(fields[1])
		if err != nil {
			return Spec{}, err
		}
		if n%1440 == 0 && n/1440 == 1 {
			return Spec{Kind: "daily"}, nil
		}
		if n%60 == 0 && n/60 <= 23 {
			return Spec{Kind: "hourly", EveryMin: n / 60, Minute: 0}, nil
		}
		if n < 60 {
			return Spec{Kind: "minute", EveryMin: n}, nil
		}
		return Spec{}, fmt.Errorf("every 间隔 %d 分钟无法表示：请用 <60m 或整小时/整天的倍数", n)
	}
	if len(fields) == 2 && fields[0] == "daily" {
		h, m, err := parseClock(fields[1])
		if err != nil {
			return Spec{}, err
		}
		return Spec{Kind: "daily", Hour: h, Minute: m}, nil
	}
	if len(fields) == 3 && fields[0] == "weekly" {
		var days []string
		for _, d := range strings.Split(fields[1], ",") {
			wd, ok := weekdayNames[strings.TrimSpace(d)]
			if !ok {
				return Spec{}, fmt.Errorf("未知星期 %q（可用 mon/tue/wed/thu/fri/sat/sun）", d)
			}
			days = append(days, wd)
		}
		h, m, err := parseClock(fields[2])
		if err != nil {
			return Spec{}, err
		}
		return Spec{Kind: "weekly", Weekdays: days, Hour: h, Minute: m}, nil
	}
	if len(fields) == 3 && fields[0] == "monthly" {
		day, err := strconv.Atoi(fields[1])
		if err != nil || day < 1 || day > 31 {
			return Spec{}, fmt.Errorf("monthly 日期 %q 非法（1-31）", fields[1])
		}
		h, m, err := parseClock(fields[2])
		if err != nil {
			return Spec{}, err
		}
		return Spec{Kind: "monthly", Day: day, Hour: h, Minute: m}, nil
	}
	return Spec{}, fmt.Errorf("无法识别的 schedule %q（支持 every/daily/weekly/monthly 或 5 段 cron）", raw)
}

// CronExpr 渲染成 Linux cron 表达式。
func (s Spec) CronExpr() string {
	switch s.Kind {
	case "minute":
		return fmt.Sprintf("*/%d * * * *", s.EveryMin)
	case "hourly":
		n := s.EveryMin
		if n <= 0 {
			n = 1
		}
		return fmt.Sprintf("%d */%d * * *", s.Minute, n)
	case "daily":
		return fmt.Sprintf("%d %d * * *", s.Minute, s.Hour)
	case "weekly":
		return fmt.Sprintf("%d %d * * %s", s.Minute, s.Hour, strings.Join(s.Weekdays, ","))
	case "monthly":
		return fmt.Sprintf("%d %d %d * *", s.Minute, s.Hour, s.Day)
	case "cron":
		return s.Cron
	}
	return ""
}

// String 返回人类可读的调度描述。
func (s Spec) String() string {
	switch s.Kind {
	case "minute":
		return fmt.Sprintf("每 %d 分钟", s.EveryMin)
	case "hourly":
		if s.EveryMin > 1 {
			return fmt.Sprintf("每 %d 小时（第 %d 分）", s.EveryMin, s.Minute)
		}
		return fmt.Sprintf("每小时第 %d 分", s.Minute)
	case "daily":
		return fmt.Sprintf("每天 %02d:%02d", s.Hour, s.Minute)
	case "weekly":
		return fmt.Sprintf("每周 %s %02d:%02d", strings.Join(s.Weekdays, ","), s.Hour, s.Minute)
	case "monthly":
		return fmt.Sprintf("每月 %d 日 %02d:%02d", s.Day, s.Hour, s.Minute)
	case "cron":
		return "cron: " + s.Cron
	}
	return ""
}

// WindowsScheduleArgs 把调度规则映射为 schtasks /Create 的 /SC 段。
// Windows 计划任务不支持任意 cron，复杂表达式会明确报错。
func (s Spec) WindowsScheduleArgs() ([]string, error) {
	clock := fmt.Sprintf("%02d:%02d", s.Hour, s.Minute)
	switch s.Kind {
	case "minute":
		return []string{"/SC", "MINUTE", "/MO", strconv.Itoa(s.EveryMin)}, nil
	case "hourly":
		n := s.EveryMin
		if n <= 0 {
			n = 1
		}
		return []string{"/SC", "HOURLY", "/MO", strconv.Itoa(n), "/ST", clock}, nil
	case "daily":
		return []string{"/SC", "DAILY", "/ST", clock}, nil
	case "weekly":
		return []string{"/SC", "WEEKLY", "/D", strings.Join(s.Weekdays, ","), "/ST", clock}, nil
	case "monthly":
		return []string{"/SC", "MONTHLY", "/D", strconv.Itoa(s.Day), "/ST", clock}, nil
	case "cron":
		return cronToWindowsArgs(s.Cron)
	}
	return nil, fmt.Errorf("无法映射到 Windows 计划任务: %s", s.String())
}

// cronToWindowsArgs 识别常见 cron 形态并映射；无法表达时返回错误。
func cronToWindowsArgs(expr string) ([]string, error) {
	f := strings.Fields(expr)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron 表达式需 5 段: %q", expr)
	}
	min, hour, dom, mon, dow := f[0], f[1], f[2], f[3], f[4]
	if mon != "*" {
		return nil, fmt.Errorf("Windows 计划任务不支持按月份限定（%q），请改用 every/daily/weekly/monthly", expr)
	}
	// */N * * * *
	if strings.HasPrefix(min, "*/") && hour == "*" && dom == "*" && dow == "*" {
		n, err := strconv.Atoi(strings.TrimPrefix(min, "*/"))
		if err == nil && n > 0 {
			return []string{"/SC", "MINUTE", "/MO", strconv.Itoa(n)}, nil
		}
	}
	minN, errM := strconv.Atoi(min)
	if errM != nil {
		return nil, fmt.Errorf("Windows 计划任务无法表达 cron 分钟段 %q", min)
	}
	clock := fmt.Sprintf("%02d:%02d", mustAtoi(hour), minN)
	if hour == "*" && dom == "*" && dow == "*" {
		return []string{"/SC", "HOURLY", "/MO", "1", "/ST", clock}, nil
	}
	hourN, errH := strconv.Atoi(hour)
	if errH != nil {
		return nil, fmt.Errorf("Windows 计划任务无法表达 cron 小时段 %q", hour)
	}
	clock = fmt.Sprintf("%02d:%02d", hourN, minN)
	if dom == "*" && dow == "*" {
		return []string{"/SC", "DAILY", "/ST", clock}, nil
	}
	if dom == "*" && dow != "*" {
		var days []string
		for _, d := range strings.Split(dow, ",") {
			wd, ok := weekdayNames[d]
			if !ok {
				return nil, fmt.Errorf("无法识别 cron 星期 %q", d)
			}
			days = append(days, wd)
		}
		return []string{"/SC", "WEEKLY", "/D", strings.Join(days, ","), "/ST", clock}, nil
	}
	if dow == "*" {
		day, err := strconv.Atoi(dom)
		if err == nil && day >= 1 && day <= 31 {
			return []string{"/SC", "MONTHLY", "/D", strconv.Itoa(day), "/ST", clock}, nil
		}
	}
	return nil, fmt.Errorf("Windows 计划任务无法表达 cron %q，请改用 every/daily/weekly/monthly", expr)
}

func mustAtoi(s string) int { n, _ := strconv.Atoi(s); return n }

func parseEvery(v string) (int, error) {
	v = strings.TrimSpace(strings.ToLower(v))
	mult := 1
	switch {
	case strings.HasSuffix(v, "m"):
		v = strings.TrimSuffix(v, "m")
	case strings.HasSuffix(v, "h"):
		v, mult = strings.TrimSuffix(v, "h"), 60
	case strings.HasSuffix(v, "d"):
		v, mult = strings.TrimSuffix(v, "d"), 1440
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("every 间隔 %q 非法（示例 5m / 2h）", v)
	}
	return n * mult, nil
}

func parseClock(v string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(v), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("时间 %q 非法（应为 HH:MM）", v)
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("时间 %q 非法（应为 00:00-23:59）", v)
	}
	return h, m, nil
}

func validateCronField(f string, min, max int) error {
	if f == "*" {
		return nil
	}
	for _, part := range strings.Split(f, ",") {
		if strings.HasPrefix(part, "*/") {
			n, err := strconv.Atoi(strings.TrimPrefix(part, "*/"))
			if err != nil || n <= 0 || n > max {
				return fmt.Errorf("步进值非法")
			}
			continue
		}
		if strings.Contains(part, "-") {
			lo, hi, ok := strings.Cut(part, "-")
			a, e1 := strconv.Atoi(lo)
			b, e2 := strconv.Atoi(hi)
			if !ok || e1 != nil || e2 != nil || a < min || b > max || a > b {
				return fmt.Errorf("范围非法")
			}
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < min || n > max {
			return fmt.Errorf("取值需在 %d-%d", min, max)
		}
	}
	return nil
}
