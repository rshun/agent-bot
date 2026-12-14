// Package schedule turns Codex's reading of a scheduling request into run times.
package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	atLayout      = "2006-01-02 15:04"
	clockLayout   = "15:04"
	isoDateLayout = "2006-01-02"
	compactLayout = "20060102"
)

// Spec is when a task runs.
type Spec struct {
	// Kind is once, daily, weekly, monthly, interval, dates or cron.
	Kind string `json:"kind"`
	// At is the local date and time of a once task.
	At string `json:"at,omitempty"`
	// Time is the local HH:MM of a daily, weekly, monthly or dates task.
	Time string `json:"time,omitempty"`
	// Times holds multiple local HH:MM values when a daily, weekly, monthly or dates task runs multiple times per day.
	Times []string `json:"times,omitempty"`
	// Weekdays uses 0 for Sunday through 6 for Saturday.
	Weekdays []int `json:"weekdays,omitempty"`
	// MonthDays uses 1..31, or -1 for the last day of each month.
	MonthDays    []int  `json:"month_days,omitempty"`
	EveryMinutes int    `json:"every_minutes,omitempty"`
	DateFile     string `json:"date_file,omitempty"`
	// Cron holds a standard 5-field cron expression ("min hour dom month dow") when Kind == "cron".
	Cron string `json:"cron,omitempty"`
	// SkipDates holds temporary local dates (YYYY-MM-DD) on which this task should not run.
	SkipDates []string `json:"skip_dates,omitempty"`
}

// Parsed is Codex's structured answer to a scheduling request.
type Parsed struct {
	Spec
	// Action is create (default), skip, unskip, pause, resume, delete, run, update or none.
	Action            string `json:"action,omitempty"`
	TaskID            int64  `json:"task_id,omitempty"`
	TargetPlatform    string `json:"target_platform,omitempty"`
	TargetDestination string `json:"target_destination,omitempty"`
	Prompt            string `json:"prompt"`
	Summary           string `json:"summary"`
	Error             string `json:"error,omitempty"`
}

// ExistingTask describes a task already scheduled in the chat so Codex can
// match natural-language skip, pause, resume or delete requests without an ID.
type ExistingTask struct {
	ID             int64
	Summary        string
	Prompt         string
	TargetPlatform string
	TargetLabel    string
	NextRun        time.Time
	Paused         bool
	SkipDates      []string
}

// Schema is passed to codex with --output-schema (OpenAI strict JSON Schema compatible).
const Schema = `{"type":"object","additionalProperties":false,` +
	`"required":["action","task_id","kind","at","time","times","weekdays","month_days","every_minutes","date_file","cron","skip_dates","target_platform","target_destination","prompt","summary","error"],` +
	`"properties":{` +
	`"action":{"type":"string","enum":["create","skip","unskip","pause","resume","delete","run","update","none"]},` +
	`"task_id":{"type":"integer","description":"ID of the existing task when action is skip, unskip, pause, resume, delete, run or update; 0 otherwise"},` +
	`"kind":{"type":"string","enum":["none","once","daily","weekly","monthly","interval","dates","cron"],"description":"schedule type when creating or updating a schedule; \"none\" when not setting or changing the schedule"},` +
	`"at":{"type":"string","description":"once: local time YYYY-MM-DD HH:MM; empty string otherwise"},` +
	`"time":{"type":"string","description":"daily, weekly, monthly or dates: primary local HH:MM; empty string otherwise"},` +
	`"times":{"type":"array","items":{"type":"string"},"description":"daily, weekly, monthly or dates with multiple times per day: list of local HH:MM strings in chronological order (e.g. [\"06:01\",\"11:02\",\"16:03\"]); empty array if only one time"},` +
	`"weekdays":{"type":"array","items":{"type":"integer"},"description":"weekly: days of week 0 (Sunday) through 6 (Saturday); empty array otherwise"},` +
	`"month_days":{"type":"array","items":{"type":"integer"},"description":"monthly: days of month 1..31, or -1 for last day of month; empty array otherwise"},` +
	`"every_minutes":{"type":"integer","description":"interval: repeat interval in minutes (>= 1); 0 otherwise"},` +
	`"date_file":{"type":"string","description":"dates: absolute path to a file of YYYY-MM-DD or YYYYMMDD dates; empty string otherwise"},` +
	`"cron":{"type":"string","description":"cron: standard 5-field cron expression (min hour dom month dow); empty string otherwise"},` +
	`"skip_dates":{"type":"array","items":{"type":"string"},"description":"skip/unskip: specific local dates in YYYY-MM-DD to temporarily skip or unskip (e.g. [\"2026-12-15\",\"2026-12-17\"]); empty array when skipping only the single next run or not applicable"},` +
	`"target_platform":{"type":"string","enum":["none","all","telegram","discord","slack","feishu","dingtalk"],"description":"target delivery platform: \"telegram\", \"discord\", \"slack\", \"feishu\", or \"dingtalk\" when user asks to push only to one platform, \"all\" when explicitly requesting all platforms, or \"none\" when not mentioned"},` +
	`"target_destination":{"type":"string","description":"specific topic or group destination name (e.g. \"技术\", \"Amazon\") when user asks to push to a named topic/group, \"here\" when pushing to current topic/group, \"dm\" when restoring private-chat push, or \"\" when not mentioned"},` +
	`"prompt":{"type":"string","description":"static reminder message text to deliver verbatim to the user when the OS scheduler triggers the task (no AI is called at trigger time); empty string if not applicable"},` +
	`"summary":{"type":"string","description":"short Chinese summary of the schedule and task; empty string if not applicable"},` +
	`"error":{"type":"string","description":"short Chinese error message if the schedule is invalid or missing; empty string otherwise"}}}`

// Prompt asks Codex to read text as a schedule or task management request relative to now.
func Prompt(text string, now time.Time, loc *time.Location, tasks ...ExistingTask) string {
	return PromptForPlatform("", text, now, loc, tasks...)
}

// PromptForPlatform is like Prompt and also includes the user's current chat platform so
// relative phrases such as "只推当前平台" can be resolved accurately.
func PromptForPlatform(currentPlatform, text string, now time.Time, loc *time.Location, tasks ...ExistingTask) string {
	return PromptWithDestinations(currentPlatform, "", nil, text, now, loc, tasks...)
}

// PromptWithDestinations includes the current platform, current topic label (if any),
// and registered named topic/group destinations (such as "技术" or "Amazon") so natural-language
// topic routing requests can be parsed accurately.
func PromptWithDestinations(currentPlatform, currentTopic string, knownDestinations []string, text string, now time.Time, loc *time.Location, tasks ...ExistingTask) string {
	local := now.In(loc)
	var platLine string
	if p := strings.TrimSpace(currentPlatform); p != "" {
		if tp := strings.TrimSpace(currentTopic); tp != "" {
			platLine = fmt.Sprintf("\nCurrent chat platform: %s (inside topic/group: %s).", p, tp)
		} else {
			platLine = fmt.Sprintf("\nCurrent chat platform: %s.", p)
		}
	}
	if len(knownDestinations) > 0 {
		platLine += "\nRegistered topic/group destinations: " + strings.Join(knownDestinations, ", ") + "."
	}
	var taskBlock strings.Builder
	if len(tasks) > 0 {
		taskBlock.WriteString("\nExisting tasks in this chat:\n")
		for _, t := range tasks {
			status := "active, next " + t.NextRun.In(loc).Format(atLayout)
			if t.Paused {
				status = "paused"
			}
			if len(t.SkipDates) > 0 {
				status += "; skip " + strings.Join(t.SkipDates, ",")
			}
			switch {
			case t.TargetLabel != "" && t.TargetPlatform != "":
				fmt.Fprintf(&taskBlock, "- #%d: %s (prompt: %s; push: %s #%s; %s)\n", t.ID, t.Summary, t.Prompt, t.TargetPlatform, t.TargetLabel, status)
			case t.TargetLabel != "":
				fmt.Fprintf(&taskBlock, "- #%d: %s (prompt: %s; push: #%s; %s)\n", t.ID, t.Summary, t.Prompt, t.TargetLabel, status)
			case t.TargetPlatform != "":
				fmt.Fprintf(&taskBlock, "- #%d: %s (prompt: %s; push: %s only; %s)\n", t.ID, t.Summary, t.Prompt, t.TargetPlatform, status)
			default:
				fmt.Fprintf(&taskBlock, "- #%d: %s (prompt: %s; %s)\n", t.ID, t.Summary, t.Prompt, status)
			}
		}
	}
	return fmt.Sprintf(`Current local time: %s %s (%s, %s).%s%s
Turn the scheduling request below into JSON (set unused "kind" or "target_platform" enum fields to "none", fill other unused string fields with "", unused array fields with [], and unused integer fields with 0).
- To create a new scheduled task, set "action" to "create":
  - kind "once": set "at" to the local time as YYYY-MM-DD HH:MM.
  - kind "daily": set "time" to HH:MM. If multiple specific times of day are requested (e.g. "每天早上6点1分，11点2分，16点3分"), set "times" to ["06:01","11:02","16:03"] and "time" to the first time "06:01" (do NOT use kind "cron" when different hours have different minutes).
  - kind "weekly": set "time" to HH:MM (or "times" if multiple times per day) and "weekdays" (0 = Sunday ... 6 = Saturday; e.g. weekdays [1,2,3,4,5] for workdays/weekdays).
  - kind "monthly": set "time" to HH:MM (or "times" if multiple times per day) and "month_days" (1..31, or -1 for the last day of each month; e.g. "每月1号和15号早上9点" -> [1,15], "每月最后一天18:00" -> [-1]).
  - kind "interval": set "every_minutes".
  - kind "dates": when the request says to run according to dates in a file, set "date_file" to the file path and "time" to HH:MM (or "times" if multiple times per day; default "09:00" if no time of day is specified).
  - kind "cron": when the user provides a 5-field cron expression or a recurring schedule where all hours share the same minute pattern (e.g. "每小时整点", "工作日9点到15点每小时"), set "cron" to a standard 5-field cron expression "min hour dom month dow".
  - "target_platform": set to "none" by default (pushes to all configured platforms). Set to "telegram" (TG), "discord" (DC), "slack", "feishu" (飞书/Lark), or "dingtalk" (钉钉) ONLY if the user asks to push to a single platform (e.g. "只推TG", "仅发Discord", "只发飞书", "仅推钉钉", "只发Slack", or "只推当前平台"/"只发这里" resolved from Current chat platform); set to "all" if explicitly requesting all platforms.
  - "target_destination": leave "" by default (private DM delivery). Set to the topic/group name (e.g. "技术", "Amazon") when the user asks to push to a specific named topic or group (e.g. "发到技术话题", "推到Amazon话题", "只发到 Telegram 的技术话题"), set to "here" when asking to push to the current topic/group (e.g. "发到当前话题", "发到本群", "发到这里"), or set to "dm" when asking to switch back to private DM delivery (e.g. "改成发私聊").
  - "prompt": static reminder text to send directly to the user when the OS scheduler triggers the task (the OS delivers this message verbatim without invoking AI at trigger time), in the user's language, without the schedule or platform routing instruction.
  - "summary": one short Chinese line such as "每天 09:00：检查晨间日程" or "每天 06:01/11:02/16:03：发送提醒消息".
- To manage an existing task in natural language:
  - "action" = "run": immediately run/test an existing task once right now without changing its schedule (e.g. "现在试跑一下定时任务", "请试运行一下任务2", "运行一下#2", "马上执行一次任务1", "跑一下抽单词那个任务").
  - "action" = "update": change an existing task's schedule/time, prompt, target platform, and/or target topic destination (e.g. "把定时任务改到每天 10:00", "把任务2改成每个工作日 09:30", "把任务1改成只推送TG", "把任务1改发到技术话题", "把任务2发到Amazon话题", "把任务1改成发私聊", "把任务1改成全平台推送"); fill the new schedule fields ("kind", "at"/"time"/"times"/"weekdays"/"month_days"/"every_minutes"/"date_file"/"cron") and set "summary" when changing the schedule, or set "kind" to "none" when ONLY changing "target_platform", "target_destination", or "prompt" ("target_platform" = "telegram" / "discord" / "slack" / "feishu" / "dingtalk" / "all", or "none" if unchanged; "target_destination" = "<topic name>" / "here" / "dm", or "" if unchanged).
  - "action" = "skip": cancel/skip the next run OR specific temporary date(s) while keeping the underlying schedule intact:
    - To skip only the single next upcoming run (e.g. "取消明天的定时任务", "明天不用执行了", "跳过下次"), leave "skip_dates" as [].
    - To temporarily skip/pause one or more specific dates (e.g. "本周二和周四暂停执行", "12月15日和17日不执行", "下周一到周三跳过", "今天和周五停跑"), resolve each requested day relative to Current local time into YYYY-MM-DD strings in "skip_dates" (e.g. ["2026-12-15","2026-12-17"]); do NOT use "pause" (which pauses indefinitely) or "update" (which permanently alters the recurring weekdays).
  - "action" = "unskip": remove temporary skip dates from a task (e.g. "取消任务2的跳过日期", "本周四恢复正常执行"); put specific YYYY-MM-DD dates in "skip_dates" to restore only those days, or leave "skip_dates" as [] to clear all skip dates.
  - "action" = "pause": pause an active task indefinitely until resumed (e.g. "暂停定时任务", "先停一下任务2").
  - "action" = "resume": resume a paused task (e.g. "恢复定时任务", "恢复任务2").
  - "action" = "delete": permanently cancel/remove a task (e.g. "删除定时任务", "删掉任务2", "取消#2").
  - Set "task_id" to the matching task's ID from the existing tasks list ("任务2" / "#2" -> task_id 2; if there is only one existing task and no ID is given, use its ID; if multiple tasks exist and the target is ambiguous, set "error" to "请说明要操作哪个定时任务").
- If the message is an ordinary chat question or conversation rather than creating/running/modifying/deleting a scheduled task (including meta-questions asking whether a scheduled-task feature is implemented, how to use it, or explaining examples such as "这个功能是否已经实现" / "怎么用"), set "action" to "none" (with "kind" and "target_platform" set to "none").
- If the user clearly intends to create or update a scheduled task but gives an invalid or missing time, set "error" to "<short reason in Chinese>".

Request: %s`, local.Format(atLayout), local.Weekday(), local.Format("MST"), loc.String(), platLine, taskBlock.String(), text)
}

// Decode reads the structured output, falling back to JSON in the reply text.
func Decode(structured json.RawMessage, text string) (Parsed, error) {
	raw := []byte(strings.TrimSpace(string(structured)))
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte(stripFence(text))
	}
	var p Parsed
	if err := json.Unmarshal(raw, &p); err != nil {
		return Parsed{}, fmt.Errorf("decode schedule: %w", err)
	}
	p.Kind = normalizeKind(p.Kind)
	p.DateFile = strings.TrimSpace(p.DateFile)
	p.Cron = strings.TrimSpace(p.Cron)
	p.TargetPlatform = normalizeTargetPlatform(p.TargetPlatform)
	p.TargetDestination = normalizeTargetDestination(p.TargetDestination)
	p.normalizeTimes()
	if p.DateFile != "" {
		p.Kind = "dates"
	} else if p.Cron != "" && p.Kind == "" {
		p.Kind = "cron"
	}
	if p.Kind == "dates" && strings.TrimSpace(p.Time) == "" && len(p.Times) == 0 {
		p.Time = "09:00"
	}
	if len(p.SkipDates) > 0 {
		if norm, err := NormalizeSkipDates(p.SkipDates, time.Local); err == nil {
			p.SkipDates = norm
		}
	}
	return p, nil
}

func normalizeKind(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" || k == "none" {
		return ""
	}
	return k
}

func normalizeTargetPlatform(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return ""
	case "telegram", "tg":
		return "telegram"
	case "discord", "dc":
		return "discord"
	case "slack":
		return "slack"
	case "feishu", "lark", "fs", "飞书":
		return "feishu"
	case "dingtalk", "ding", "dt", "钉钉":
		return "dingtalk"
	case "all", "both", "全平台", "双端", "双平台", "多平台", "全部":
		return "all"
	default:
		return ""
	}
}

func normalizeTargetDestination(raw string) string {
	trimmed := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(raw), "#＃"))
	switch strings.ToLower(trimmed) {
	case "", "none":
		return ""
	case "here", "current", "this", "当前", "当前话题", "本话题", "这个话题", "当前群", "本群", "当前频道", "这里":
		return "here"
	case "dm", "private", "私聊", "私信":
		return "dm"
	default:
		return trimmed
	}
}

func (s *Spec) normalizeTimes() {
	var raw []string
	if len(s.Times) > 0 {
		raw = append(raw, s.Times...)
	}
	if strings.TrimSpace(s.Time) != "" {
		parts := strings.FieldsFunc(s.Time, func(r rune) bool {
			return r == ',' || r == '，' || r == '、' || r == ';' || r == '；'
		})
		if len(parts) > 1 {
			raw = append(raw, parts...)
		} else if len(raw) == 0 {
			s.Time = strings.TrimSpace(s.Time)
			return
		} else {
			raw = append([]string{s.Time}, raw...)
		}
	}
	seen := make(map[string]bool, len(raw))
	var cleaned []string
	for _, item := range raw {
		t := strings.TrimSpace(item)
		if t == "" {
			continue
		}
		if hr, min, err := clock(t); err == nil {
			t = fmt.Sprintf("%02d:%02d", hr, min)
		}
		if !seen[t] {
			seen[t] = true
			cleaned = append(cleaned, t)
		}
	}
	sort.SliceStable(cleaned, func(i, j int) bool {
		hi, mi, errI := clock(cleaned[i])
		hj, mj, errJ := clock(cleaned[j])
		if errI == nil && errJ == nil {
			return hi*60+mi < hj*60+mj
		}
		return cleaned[i] < cleaned[j]
	})
	switch len(cleaned) {
	case 0:
		s.Times = nil
		s.Time = strings.TrimSpace(s.Time)
	case 1:
		s.Time = cleaned[0]
		s.Times = nil
	default:
		s.Time = cleaned[0]
		s.Times = cleaned
	}
}

func (s Spec) clocks() ([][2]int, error) {
	var list []string
	if len(s.Times) > 0 {
		list = append(list, s.Times...)
		if t := strings.TrimSpace(s.Time); t != "" {
			found := false
			for _, v := range list {
				if strings.TrimSpace(v) == t {
					found = true
					break
				}
			}
			if !found {
				list = append([]string{t}, list...)
			}
		}
	} else if t := strings.TrimSpace(s.Time); t != "" {
		list = []string{t}
	}
	if len(list) == 0 {
		return nil, errors.New("时刻格式不对")
	}
	seen := make(map[[2]int]bool, len(list))
	out := make([][2]int, 0, len(list))
	for _, item := range list {
		hr, min, err := clock(strings.TrimSpace(item))
		if err != nil {
			return nil, err
		}
		hm := [2]int{hr, min}
		if !seen[hm] {
			seen[hm] = true
			out = append(out, hm)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i][0]*60+out[i][1] < out[j][0]*60+out[j][1]
	})
	return out, nil
}

func stripFence(text string) string {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "```") {
		return text
	}
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[i+1:]
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "```"))
}

// Validate checks a spec before it is saved. Errors are short Chinese reasons.
func (s Spec) Validate(now time.Time, loc *time.Location, minInterval time.Duration) error {
	switch s.Kind {
	case "once":
		at, err := time.ParseInLocation(atLayout, s.At, loc)
		if err != nil {
			return errors.New("时间格式不对")
		}
		if !at.After(now) {
			return errors.New("这个时间已经过去了")
		}
	case "daily":
		clocks, err := s.clocks()
		if err != nil {
			return err
		}
		if err := validateClocksInterval(clocks, minInterval); err != nil {
			return err
		}
	case "weekly":
		clocks, err := s.clocks()
		if err != nil {
			return err
		}
		if err := validateClocksInterval(clocks, minInterval); err != nil {
			return err
		}
		if len(s.Weekdays) == 0 {
			return errors.New("没有说是星期几")
		}
		for _, d := range s.Weekdays {
			if d < 0 || d > 6 {
				return errors.New("星期几不对")
			}
		}
	case "monthly":
		clocks, err := s.clocks()
		if err != nil {
			return err
		}
		if err := validateClocksInterval(clocks, minInterval); err != nil {
			return err
		}
		if len(s.MonthDays) == 0 {
			return errors.New("没有说是每月几号")
		}
		for _, d := range s.MonthDays {
			if d == 0 || d < -1 || d > 31 {
				return errors.New("每月日期需在 1..31 之间（或 -1 表示月末最后一天）")
			}
		}
	case "interval":
		if s.EveryMinutes <= 0 {
			return errors.New("没有说间隔多久")
		}
		if time.Duration(s.EveryMinutes)*time.Minute < minInterval {
			return fmt.Errorf("周期任务的间隔不能少于 %d 分钟", int(minInterval/time.Minute))
		}
	case "dates":
		clocks, err := s.clocks()
		if err != nil {
			return err
		}
		if err := validateClocksInterval(clocks, minInterval); err != nil {
			return err
		}
		if _, err := readDateFile(s.DateFile, loc); err != nil {
			return err
		}
		if _, ok := s.Next(now, loc); !ok {
			return errors.New("日期文件中没有未来的执行时间")
		}
	case "cron":
		if _, err := ParseCron(s.Cron); err != nil {
			return err
		}
		t1, ok1 := NextCron(s.Cron, now, loc)
		if !ok1 {
			return errors.New("Cron 表达式没有未来的执行时间")
		}
		if minInterval > time.Minute {
			if t2, ok2 := NextCron(s.Cron, t1, loc); ok2 && t2.Sub(t1) < minInterval {
				return fmt.Errorf("周期任务的间隔不能少于 %d 分钟", int(minInterval/time.Minute))
			}
		}
	default:
		return errors.New("不支持这种时间规则")
	}
	if len(s.SkipDates) > 0 {
		if _, err := NormalizeSkipDates(s.SkipDates, loc); err != nil {
			return err
		}
	}
	return nil
}

// NormalizeSkipDates validates, normalizes (to YYYY-MM-DD), deduplicates, and sorts skip dates.
func NormalizeSkipDates(raw []string, loc *time.Location) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if loc == nil {
		loc = time.Local
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		d, err := parseDateLine(trimmed, loc)
		if err != nil {
			return nil, fmt.Errorf("跳过日期 %q 格式不对（需为 YYYY-MM-DD 或 YYYYMMDD）", trimmed)
		}
		iso := d.Format(isoDateLayout)
		if !seen[iso] {
			seen[iso] = true
			out = append(out, iso)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

// IsSkippedDate reports whether t falls on any local date in s.SkipDates.
func (s Spec) IsSkippedDate(t time.Time, loc *time.Location) bool {
	if len(s.SkipDates) == 0 {
		return false
	}
	if loc == nil {
		loc = time.Local
	}
	day := t.In(loc).Format(isoDateLayout)
	for _, d := range s.SkipDates {
		if strings.TrimSpace(d) == day {
			return true
		}
	}
	return false
}

// PruneSkipDates drops skip dates strictly before today in loc, normalizes the rest,
// and reports whether s.SkipDates changed.
func (s *Spec) PruneSkipDates(now time.Time, loc *time.Location) bool {
	if s == nil || len(s.SkipDates) == 0 {
		return false
	}
	if loc == nil {
		loc = time.Local
	}
	today := now.In(loc).Format(isoDateLayout)
	norm, err := NormalizeSkipDates(s.SkipDates, loc)
	if err != nil {
		// Fall back to exact string comparison so partially corrupt lists still drop expired ISO dates.
		var kept []string
		for _, raw := range s.SkipDates {
			d := strings.TrimSpace(raw)
			if d != "" && d >= today {
				kept = append(kept, d)
			}
		}
		changed := !equalStringSlices(s.SkipDates, kept)
		s.SkipDates = kept
		return changed
	}
	var kept []string
	for _, d := range norm {
		if d >= today {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		kept = nil
	}
	changed := !equalStringSlices(s.SkipDates, kept)
	s.SkipDates = kept
	return changed
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func validateClocksInterval(clocks [][2]int, minInterval time.Duration) error {
	if len(clocks) <= 1 || minInterval <= time.Minute {
		return nil
	}
	minMins := int(minInterval / time.Minute)
	for i := 1; i < len(clocks); i++ {
		diff := (clocks[i][0]*60 + clocks[i][1]) - (clocks[i-1][0]*60 + clocks[i-1][1])
		if diff < minMins {
			return fmt.Errorf("周期任务的间隔不能少于 %d 分钟", minMins)
		}
	}
	return nil
}

func clock(text string) (hour, minute int, err error) {
	t, err := time.Parse(clockLayout, text)
	if err != nil {
		return 0, 0, errors.New("时刻格式不对")
	}
	return t.Hour(), t.Minute(), nil
}

// Next returns the first run strictly after after, honouring any temporary SkipDates.
// ok is false when a once/dates task has no future runs left.
func (s Spec) Next(after time.Time, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.Local
	}
	if len(s.SkipDates) == 0 {
		return s.nextRaw(after, loc)
	}
	maxIters := len(s.SkipDates)*48 + 512
	cur := after
	for i := 0; i < maxIters; i++ {
		cand, ok := s.nextRaw(cur, loc)
		if !ok {
			return time.Time{}, false
		}
		if !s.IsSkippedDate(cand, loc) {
			return cand, true
		}
		if s.Kind == "interval" {
			cur = cand
			continue
		}
		cLoc := cand.In(loc)
		cur = time.Date(cLoc.Year(), cLoc.Month(), cLoc.Day(), 23, 59, 59, int(time.Second-1), loc)
	}
	return time.Time{}, false
}

func (s Spec) nextRaw(after time.Time, loc *time.Location) (time.Time, bool) {
	switch s.Kind {
	case "once":
		at, err := time.ParseInLocation(atLayout, s.At, loc)
		if err != nil || !at.After(after) {
			return time.Time{}, false
		}
		return at, true
	case "interval":
		if s.EveryMinutes <= 0 {
			return time.Time{}, false
		}
		return after.Add(time.Duration(s.EveryMinutes) * time.Minute), true
	case "daily", "weekly":
		clocks, err := s.clocks()
		if err != nil {
			return time.Time{}, false
		}
		local := after.In(loc)
		for i := 0; i <= 7; i++ {
			day := local.AddDate(0, 0, i)
			for _, hm := range clocks {
				candidate := time.Date(day.Year(), day.Month(), day.Day(), hm[0], hm[1], 0, 0, loc)
				if candidate.After(after) && (s.Kind == "daily" || s.onWeekday(candidate.Weekday())) {
					return candidate, true
				}
			}
		}
	case "monthly":
		clocks, err := s.clocks()
		if err != nil || len(s.MonthDays) == 0 {
			return time.Time{}, false
		}
		local := after.In(loc)
		for i := 0; i <= 1465; i++ {
			baseDay := time.Date(local.Year(), local.Month(), local.Day()+i, 0, 0, 0, 0, loc)
			if !s.onMonthDay(baseDay) {
				continue
			}
			for _, hm := range clocks {
				candidate := time.Date(baseDay.Year(), baseDay.Month(), baseDay.Day(), hm[0], hm[1], 0, 0, loc)
				if candidate.After(after) {
					return candidate, true
				}
			}
		}
	case "cron":
		return NextCron(s.Cron, after, loc)
	case "dates":
		clocks, err := s.clocks()
		if err != nil {
			return time.Time{}, false
		}
		dates, err := readDateFile(s.DateFile, loc)
		if err != nil {
			return time.Time{}, false
		}
		var best time.Time
		for _, d := range dates {
			for _, hm := range clocks {
				candidate := time.Date(d.Year(), d.Month(), d.Day(), hm[0], hm[1], 0, 0, loc)
				if candidate.After(after) && (best.IsZero() || candidate.Before(best)) {
					best = candidate
				}
			}
		}
		if best.IsZero() {
			return time.Time{}, false
		}
		return best, true
	}
	return time.Time{}, false
}

func (s Spec) onWeekday(day time.Weekday) bool {
	for _, d := range s.Weekdays {
		if time.Weekday(d) == day {
			return true
		}
	}
	return false
}

func (s Spec) onMonthDay(day time.Time) bool {
	dom := day.Day()
	isLast := day.AddDate(0, 0, 1).Day() == 1
	for _, d := range s.MonthDays {
		if d == dom || (d == -1 && isLast) {
			return true
		}
	}
	return false
}

func readDateFile(path string, loc *time.Location) ([]time.Time, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("没有指定日期文件")
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("日期文件需使用绝对路径")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("无法读取日期文件")
	}
	content := strings.TrimPrefix(string(data), "\ufeff")
	lines := strings.Split(content, "\n")
	var dates []time.Time
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		d, err := parseDateLine(line, loc)
		if err != nil {
			return nil, fmt.Errorf("日期文件第 %d 行格式不对（需为 YYYY-MM-DD 或 YYYYMMDD）", i+1)
		}
		dates = append(dates, d)
	}
	if len(dates) == 0 {
		return nil, errors.New("日期文件为空")
	}
	return dates, nil
}

func parseDateLine(line string, loc *time.Location) (time.Time, error) {
	switch len(line) {
	case len(isoDateLayout):
		return time.ParseInLocation(isoDateLayout, line, loc)
	case len(compactLayout):
		return time.ParseInLocation(compactLayout, line, loc)
	default:
		return time.Time{}, errors.New("invalid date format")
	}
}

// MatchesRun reports whether a cron trigger at now should execute a task whose
// recorded nextRun is nextRun. It honours skipped runs (nextRun in the future)
// and re-checks DateFile live for "dates" tasks.
func (s Spec) MatchesRun(now, nextRun time.Time, loc *time.Location) bool {
	if loc == nil {
		loc = time.Local
	}
	if !nextRun.IsZero() && nextRun.After(now.Add(45*time.Second)) {
		return false
	}
	if s.IsSkippedDate(now, loc) {
		return false
	}
	if s.Kind == "monthly" {
		return s.onMonthDay(now.In(loc))
	}
	if s.Kind == "dates" {
		dates, err := readDateFile(s.DateFile, loc)
		if err != nil {
			return false
		}
		local := now.In(loc)
		for _, d := range dates {
			if d.Year() == local.Year() && d.Month() == local.Month() && d.Day() == local.Day() {
				return true
			}
		}
		return false
	}
	return true
}
