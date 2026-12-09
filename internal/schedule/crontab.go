package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

var startupSystemLocal = time.Now().Location()

const (
	cronBegin = "# BEGIN AGENT-BOT TASKS"
	cronEnd   = "# END AGENT-BOT TASKS"
)

// CronEntry is one task rendered into the managed crontab block.
type CronEntry struct {
	ID      int64
	Spec    string
	Summary string
	NextRun time.Time
	Paused  bool
}

// CronExpr returns the primary 5-field cron expression for s in loc.
func (s Spec) CronExpr(loc *time.Location) (string, error) {
	exprs, err := s.CronExprs(loc)
	if err != nil {
		return "", err
	}
	return exprs[0], nil
}

// CronExprs returns one or more 5-field cron expressions for s in loc.
// When a daily/weekly/monthly/dates task has multiple times per day, one cron expression is returned per time.
func (s Spec) CronExprs(loc *time.Location) ([]string, error) {
	if loc == nil {
		loc = time.Local
	}
	switch s.Kind {
	case "once":
		at, err := time.ParseInLocation(atLayout, s.At, loc)
		if err != nil {
			return nil, err
		}
		return []string{fmt.Sprintf("%d %d %d %d *", at.Minute(), at.Hour(), at.Day(), int(at.Month()))}, nil
	case "daily", "dates":
		clocks, err := s.clocks()
		if err != nil {
			return nil, err
		}
		out := make([]string, len(clocks))
		for i, hm := range clocks {
			out[i] = fmt.Sprintf("%d %d * * *", hm[1], hm[0])
		}
		return out, nil
	case "weekly":
		clocks, err := s.clocks()
		if err != nil {
			return nil, errors.New("bad time")
		}
		if len(s.Weekdays) == 0 {
			return nil, errors.New("no weekdays")
		}
		days := make([]int, 0, len(s.Weekdays))
		seen := map[int]bool{}
		for _, d := range s.Weekdays {
			if d >= 0 && d <= 6 && !seen[d] {
				seen[d] = true
				days = append(days, d)
			}
		}
		sort.Ints(days)
		parts := make([]string, len(days))
		for i, d := range days {
			parts[i] = strconv.Itoa(d)
		}
		dow := strings.Join(parts, ",")
		out := make([]string, len(clocks))
		for i, hm := range clocks {
			out[i] = fmt.Sprintf("%d %d * * %s", hm[1], hm[0], dow)
		}
		return out, nil
	case "monthly":
		clocks, err := s.clocks()
		if err != nil {
			return nil, err
		}
		if len(s.MonthDays) == 0 {
			return nil, errors.New("no month_days")
		}
		seen := map[int]bool{}
		hasLast := false
		for _, d := range s.MonthDays {
			if d == -1 {
				hasLast = true
				for last := 28; last <= 31; last++ {
					seen[last] = true
				}
			} else if d >= 1 && d <= 31 {
				seen[d] = true
			}
		}
		if len(seen) == 0 && !hasLast {
			return nil, errors.New("invalid month_days")
		}
		days := make([]int, 0, len(seen))
		for d := range seen {
			days = append(days, d)
		}
		sort.Ints(days)
		parts := make([]string, len(days))
		for i, d := range days {
			parts[i] = strconv.Itoa(d)
		}
		dom := strings.Join(parts, ",")
		out := make([]string, len(clocks))
		for i, hm := range clocks {
			out[i] = fmt.Sprintf("%d %d %s * *", hm[1], hm[0], dom)
		}
		return out, nil
	case "cron":
		expr, err := ParseCron(s.Cron)
		if err != nil {
			return nil, err
		}
		return []string{expr}, nil
	case "interval":
		if s.EveryMinutes <= 0 {
			return nil, errors.New("invalid interval")
		}
		if s.EveryMinutes < 60 && 60%s.EveryMinutes == 0 {
			if s.EveryMinutes == 1 {
				return []string{"* * * * *"}, nil
			}
			return []string{fmt.Sprintf("*/%d * * * *", s.EveryMinutes)}, nil
		}
		if s.EveryMinutes == 60 {
			return []string{"0 * * * *"}, nil
		}
		if s.EveryMinutes%60 == 0 && s.EveryMinutes/60 <= 23 && 24%(s.EveryMinutes/60) == 0 {
			return []string{fmt.Sprintf("0 */%d * * *", s.EveryMinutes/60)}, nil
		}
		return []string{"* * * * *"}, nil
	default:
		return nil, errors.New("unsupported schedule kind")
	}
}

// MergeCrontab replaces the AGENT-BOT managed block in existing with entries,
// assuming the cron daemon interprets expressions in loc.
func MergeCrontab(existing string, entries []CronEntry, loc *time.Location, commandPrefix string) string {
	merged, _ := MergeCrontabInZone(existing, entries, loc, loc, commandPrefix)
	return merged
}

// MergeCrontabInZone replaces the AGENT-BOT managed block in existing with entries,
// translating task schedules from appLoc into daemonLoc (the OS cron daemon's timezone).
func MergeCrontabInZone(existing string, entries []CronEntry, appLoc, daemonLoc *time.Location, commandPrefix string) (string, error) {
	if appLoc == nil {
		appLoc = time.Local
	}
	if daemonLoc == nil {
		daemonLoc = appLoc
	}
	stripped := stripManagedBlock(existing)
	var block strings.Builder
	var count int
	var errs []error
	for _, e := range entries {
		var spec Spec
		if err := json.Unmarshal([]byte(e.Spec), &spec); err != nil {
			continue
		}
		exprs, err := CronExprsForEntryInZone(spec, e.NextRun, appLoc, daemonLoc)
		if err != nil || len(exprs) == 0 {
			if err != nil && !e.Paused {
				errs = append(errs, fmt.Errorf("任务 #%d: %w", e.ID, err))
			}
			continue
		}
		if count == 0 {
			block.WriteString(cronBegin + "\n")
		}
		count++
		summary := strings.ReplaceAll(strings.TrimSpace(e.Summary), "\n", " ")
		cmd := fmt.Sprintf("%s run-task %d", strings.TrimSpace(commandPrefix), e.ID)
		if e.Paused {
			fmt.Fprintf(&block, "# #%d [PAUSED] %s\n", e.ID, summary)
			for _, expr := range exprs {
				fmt.Fprintf(&block, "# %s %s\n", expr, cmd)
			}
			continue
		}
		extra := ""
		if spec.DateFile != "" {
			extra = fmt.Sprintf(", date_file: %s", spec.DateFile)
		}
		fmt.Fprintf(&block, "# #%d %s (next: %s%s)\n", e.ID, summary, e.NextRun.In(appLoc).Format(atLayout), extra)
		for _, expr := range exprs {
			fmt.Fprintf(&block, "%s %s\n", expr, cmd)
		}
	}
	if count > 0 {
		block.WriteString(cronEnd + "\n")
	}
	var out string
	switch {
	case stripped == "":
		out = block.String()
	case block.Len() == 0:
		out = stripped + "\n"
	default:
		out = stripped + "\n\n" + block.String()
	}
	return out, errors.Join(errs...)
}

func stripManagedBlock(existing string) string {
	lines := strings.Split(strings.ReplaceAll(existing, "\r\n", "\n"), "\n")
	var kept []string
	inBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case cronBegin, "# BEGIN GROK-BOT TASKS", "# BEGIN CODEX-BOT TASKS":
			inBlock = true
			continue
		case cronEnd, "# END GROK-BOT TASKS", "# END CODEX-BOT TASKS":
			inBlock = false
			continue
		}
		if !inBlock {
			kept = append(kept, line)
		}
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n")
}

// CronExprForEntry returns the primary 5-field cron expression for spec, anchoring hourly/multi-hour
// intervals to nextRun's minute and hour offset when nextRun is known.
func CronExprForEntry(s Spec, nextRun time.Time, loc *time.Location) (string, error) {
	exprs, err := CronExprsForEntry(s, nextRun, loc)
	if err != nil {
		return "", err
	}
	return exprs[0], nil
}

// CronExprsForEntry returns one or more 5-field cron expressions for spec in loc.
func CronExprsForEntry(s Spec, nextRun time.Time, loc *time.Location) ([]string, error) {
	return CronExprsForEntryInZone(s, nextRun, loc, loc)
}

// CronExprsForEntryInZone returns one or more 5-field cron expressions interpreted in daemonLoc
// for a task defined in appLoc.
func CronExprsForEntryInZone(s Spec, nextRun time.Time, appLoc, daemonLoc *time.Location) ([]string, error) {
	if appLoc == nil {
		appLoc = time.Local
	}
	if daemonLoc == nil {
		daemonLoc = appLoc
	}
	if s.Kind == "interval" {
		return intervalCronExprs(s.EveryMinutes, nextRun, appLoc, daemonLoc)
	}
	if sameZoneSchedule(appLoc, daemonLoc, nextRun) {
		return s.CronExprs(appLoc)
	}
	return cronExprsAcrossZones(s, nextRun, appLoc, daemonLoc)
}

func intervalCronExprs(everyMinutes int, nextRun time.Time, appLoc, daemonLoc *time.Location) ([]string, error) {
	if everyMinutes <= 0 {
		return nil, errors.New("invalid interval")
	}
	if nextRun.IsZero() {
		if !sameZoneSchedule(appLoc, daemonLoc, time.Time{}) && everyMinutes >= 60 {
			return []string{"* * * * *"}, nil
		}
		return (Spec{Kind: "interval", EveryMinutes: everyMinutes}).CronExprs(daemonLoc)
	}
	nr := nextRun.In(daemonLoc)
	if everyMinutes == 60 {
		return []string{fmt.Sprintf("%d * * * *", nr.Minute())}, nil
	}
	if everyMinutes > 60 && everyMinutes%60 == 0 {
		stepH := everyMinutes / 60
		if stepH <= 23 {
			if 24%stepH == 0 {
				offset := nr.Hour() % stepH
				if offset == 0 {
					return []string{fmt.Sprintf("%d */%d * * *", nr.Minute(), stepH)}, nil
				}
				return []string{fmt.Sprintf("%d %d-23/%d * * *", nr.Minute(), offset, stepH)}, nil
			}
			return []string{fmt.Sprintf("%d * * * *", nr.Minute())}, nil
		}
		return []string{fmt.Sprintf("%d %d * * *", nr.Minute(), nr.Hour())}, nil
	}
	g := gcdInt(everyMinutes, 60)
	if g <= 1 {
		return []string{"* * * * *"}, nil
	}
	offset := nr.Minute() % g
	if offset == 0 {
		return []string{fmt.Sprintf("*/%d * * * *", g)}, nil
	}
	return []string{fmt.Sprintf("%d-59/%d * * * *", offset, g)}, nil
}

func gcdInt(a, b int) int {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func sameZoneSchedule(a, b *time.Location, ref time.Time) bool {
	if a == b || a.String() == b.String() {
		return true
	}
	if ref.IsZero() {
		ref = time.Now()
	}
	_, offA1 := ref.In(a).Zone()
	_, offB1 := ref.In(b).Zone()
	if offA1 != offB1 {
		return false
	}
	ref2 := ref.AddDate(0, 6, 0)
	_, offA2 := ref2.In(a).Zone()
	_, offB2 := ref2.In(b).Zone()
	return offA2 == offB2
}

func cronExprsAcrossZones(s Spec, nextRun time.Time, appLoc, daemonLoc *time.Location) ([]string, error) {
	ref := nextRun
	if ref.IsZero() {
		ref = time.Now()
	}
	refApp := ref.In(appLoc)

	switch s.Kind {
	case "once":
		at, err := time.ParseInLocation(atLayout, s.At, appLoc)
		if err != nil {
			return nil, err
		}
		dAt := at.In(daemonLoc)
		return []string{fmt.Sprintf("%d %d %d %d *", dAt.Minute(), dAt.Hour(), dAt.Day(), int(dAt.Month()))}, nil

	case "daily", "dates":
		clocks, err := s.clocks()
		if err != nil {
			return nil, err
		}
		y, m, d := refApp.Date()
		seen := make(map[string]bool, len(clocks))
		var out []string
		for _, hm := range clocks {
			dTime := time.Date(y, m, d, hm[0], hm[1], 0, 0, appLoc).In(daemonLoc)
			expr := fmt.Sprintf("%d %d * * *", dTime.Minute(), dTime.Hour())
			if !seen[expr] {
				seen[expr] = true
				out = append(out, expr)
			}
		}
		return out, nil

	case "weekly":
		clocks, err := s.clocks()
		if err != nil {
			return nil, errors.New("bad time")
		}
		if len(s.Weekdays) == 0 {
			return nil, errors.New("no weekdays")
		}
		days := uniqueSortedWeekdays(s.Weekdays)
		if len(days) == 0 {
			return nil, errors.New("no weekdays")
		}
		return translateWeeklyClocks(refApp, days, clocks, appLoc, daemonLoc), nil

	case "monthly":
		clocks, err := s.clocks()
		if err != nil {
			return nil, err
		}
		if len(s.MonthDays) == 0 {
			return nil, errors.New("no month_days")
		}
		type hmKey struct{ h, m int }
		var order []hmKey
		domByHM := map[hmKey]map[int]bool{}
		for _, hm := range clocks {
			anchorApp := time.Date(refApp.Year(), refApp.Month(), 15, hm[0], hm[1], 0, 0, appLoc)
			anchorDaemon := anchorApp.In(daemonLoc)
			dayDelta := anchorDaemon.Day() - 15
			key := hmKey{h: anchorDaemon.Hour(), m: anchorDaemon.Minute()}
			if domByHM[key] == nil {
				domByHM[key] = map[int]bool{}
				order = append(order, key)
			}
			for _, d := range s.MonthDays {
				switch {
				case d == -1:
					switch {
					case dayDelta < 0:
						for last := 27; last <= 30; last++ {
							domByHM[key][last] = true
						}
					case dayDelta > 0:
						domByHM[key][1] = true
					default:
						for last := 28; last <= 31; last++ {
							domByHM[key][last] = true
						}
					}
				case d >= 1 && d <= 31:
					switch {
					case dayDelta < 0:
						if d == 1 {
							for last := 28; last <= 31; last++ {
								domByHM[key][last] = true
							}
						} else {
							domByHM[key][d-1] = true
						}
					case dayDelta > 0:
						if d+1 <= 31 {
							domByHM[key][d+1] = true
						}
						if d >= 28 {
							domByHM[key][1] = true
						}
					default:
						domByHM[key][d] = true
					}
				}
			}
		}
		if len(order) == 0 {
			return nil, errors.New("invalid month_days")
		}
		var out []string
		for _, key := range order {
			domSet := domByHM[key]
			if len(domSet) == 0 {
				return nil, errors.New("invalid month_days")
			}
			out = append(out, fmt.Sprintf("%d %d %s * *", key.m, key.h, joinSortedIntSet(domSet)))
		}
		return out, nil

	case "cron":
		st, err := AnalyzeCron(s.Cron)
		if err != nil {
			return nil, err
		}
		if st.DOMStar && len(st.Months) == 0 && len(st.Hours) > 0 && len(st.Minutes) > 0 {
			clocks := make([][2]int, 0, len(st.Hours)*len(st.Minutes))
			for _, h := range st.Hours {
				for _, m := range st.Minutes {
					clocks = append(clocks, [2]int{h, m})
				}
			}
			if st.DOWStar {
				y, m, d := refApp.Date()
				seen := make(map[string]bool, len(clocks))
				var out []string
				for _, hm := range clocks {
					dTime := time.Date(y, m, d, hm[0], hm[1], 0, 0, appLoc).In(daemonLoc)
					expr := fmt.Sprintf("%d %d * * *", dTime.Minute(), dTime.Hour())
					if !seen[expr] {
						seen[expr] = true
						out = append(out, expr)
					}
				}
				return out, nil
			}
			return translateWeeklyClocks(refApp, st.Weekdays, clocks, appLoc, daemonLoc), nil
		}
		if !nextRun.IsZero() {
			d1 := nextRun.In(daemonLoc)
			out := []string{fmt.Sprintf("%d %d %d %d *", d1.Minute(), d1.Hour(), d1.Day(), int(d1.Month()))}
			if n2, ok := NextCron(s.Cron, nextRun, appLoc); ok {
				d2 := n2.In(daemonLoc)
				expr2 := fmt.Sprintf("%d %d %d %d *", d2.Minute(), d2.Hour(), d2.Day(), int(d2.Month()))
				if expr2 != out[0] {
					out = append(out, expr2)
				}
			}
			return out, nil
		}
		return nil, fmt.Errorf("应用时区 (%s) 与系统 cron 守护进程时区 (%s) 不一致时不支持无锚点的复杂 Cron 表达式 %q", appLoc.String(), daemonLoc.String(), s.Cron)

	default:
		return nil, errors.New("unsupported schedule kind")
	}
}

func uniqueSortedWeekdays(raw []int) []int {
	seen := map[int]bool{}
	var days []int
	for _, d := range raw {
		if d >= 0 && d <= 6 && !seen[d] {
			seen[d] = true
			days = append(days, d)
		}
	}
	sort.Ints(days)
	return days
}

func translateWeeklyClocks(refApp time.Time, weekdays []int, clocks [][2]int, appLoc, daemonLoc *time.Location) []string {
	sunday := time.Date(refApp.Year(), refApp.Month(), refApp.Day()-int(refApp.Weekday()), 0, 0, 0, 0, appLoc)
	type hmKey struct{ h, m int }
	var order []hmKey
	dowByHM := map[hmKey]map[int]bool{}
	for _, d := range weekdays {
		for _, hm := range clocks {
			dTime := time.Date(sunday.Year(), sunday.Month(), sunday.Day()+d, hm[0], hm[1], 0, 0, appLoc).In(daemonLoc)
			key := hmKey{h: dTime.Hour(), m: dTime.Minute()}
			if dowByHM[key] == nil {
				dowByHM[key] = map[int]bool{}
				order = append(order, key)
			}
			dowByHM[key][int(dTime.Weekday())] = true
		}
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, fmt.Sprintf("%d %d * * %s", key.m, key.h, joinSortedIntSet(dowByHM[key])))
	}
	return out
}

func joinSortedIntSet(set map[int]bool) string {
	vals := make([]int, 0, len(set))
	for v := range set {
		vals = append(vals, v)
	}
	sort.Ints(vals)
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}

// Crontab synchronizes scheduled tasks with the OS user crontab.
type Crontab struct {
	CommandPrefix string
	// DaemonLoc is the timezone used by the OS cron daemon to interpret 5-field schedules.
	// When nil, Crontab.Sync detects the host system timezone (e.g. /etc/timezone or /etc/localtime).
	DaemonLoc *time.Location
	Read      func() (string, error)
	Write     func(string) error
}

// Name returns the display name of the crontab scheduler backend.
func (c *Crontab) Name() string {
	return "Linux crontab"
}

// NewSystemCrontabFromConfig returns a Crontab backed by the system `crontab` command.
func NewSystemCrontabFromConfig(cfg SystemConfig) (*Crontab, error) {
	if _, err := exec.LookPath("crontab"); err != nil {
		return nil, errors.New("系统未安装 crontab 命令（请安装并启动 cron 服务）")
	}
	var prefix strings.Builder
	if cfg.WorkDir != "" {
		fmt.Fprintf(&prefix, "cd %s && ", shellQuote(cfg.WorkDir))
	}
	prefix.WriteString(shellQuote(cfg.BinPath))
	if cfg.DataDir != "" {
		fmt.Fprintf(&prefix, " --data-dir %s", shellQuote(cfg.DataDir))
	}
	if cfg.EnvFile != "" {
		fmt.Fprintf(&prefix, " --env-file %s", shellQuote(cfg.EnvFile))
	}
	return &Crontab{
		CommandPrefix: prefix.String(),
		DaemonLoc:     DetectHostCronLocation(),
		Read:          readSystemCrontab,
		Write:         writeSystemCrontab,
	}, nil
}

// DetectHostCronLocation determines the timezone used by the host OS cron daemon,
// inspecting /etc/timezone and /etc/localtime on Unix hosts before falling back
// to the process's startup system timezone.
func DetectHostCronLocation() *time.Location {
	if runtime.GOOS != "windows" {
		if raw, err := os.ReadFile("/etc/timezone"); err == nil {
			if name := strings.TrimSpace(string(raw)); name != "" {
				if loc, loadErr := time.LoadLocation(name); loadErr == nil {
					return loc
				}
			}
		}
		if link, err := os.Readlink("/etc/localtime"); err == nil {
			const marker = "/zoneinfo/"
			if idx := strings.Index(link, marker); idx >= 0 {
				if name := strings.TrimSpace(link[idx+len(marker):]); name != "" {
					if loc, loadErr := time.LoadLocation(name); loadErr == nil {
						return loc
					}
				}
			}
		}
	}
	if startupSystemLocal != nil {
		return startupSystemLocal
	}
	return time.Local
}

func (c *Crontab) daemonLocation(fallback *time.Location) *time.Location {
	if c != nil && c.DaemonLoc != nil {
		return c.DaemonLoc
	}
	if fallback != nil {
		return fallback
	}
	return DetectHostCronLocation()
}

// NewSystemCrontab returns a Crontab backed by the system `crontab` command,
// or nil if the `crontab` binary is not available on this machine.
func NewSystemCrontab(binPath, workDir, envFile string) *Crontab {
	c, err := NewSystemCrontabFromConfig(SystemConfig{
		BinPath: binPath,
		WorkDir: workDir,
		EnvFile: envFile,
	})
	if err != nil {
		return nil
	}
	return c
}

// Sync updates the managed block in the user's crontab.
func (c *Crontab) Sync(entries []CronEntry, loc *time.Location) error {
	if c == nil || c.Read == nil || c.Write == nil {
		return nil
	}
	existing, err := c.Read()
	if err != nil {
		return err
	}
	updated, mergeErr := MergeCrontabInZone(existing, entries, loc, c.daemonLocation(loc), c.CommandPrefix)
	if updated != existing {
		if writeErr := c.Write(updated); writeErr != nil {
			return writeErr
		}
	}
	return mergeErr
}

func readSystemCrontab() (string, error) {
	out, err := exec.Command("crontab", "-l").CombinedOutput()
	if err != nil {
		lower := strings.ToLower(string(out))
		if strings.Contains(lower, "no crontab for") {
			return "", nil
		}
		return "", fmt.Errorf("crontab -l: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func writeSystemCrontab(content string) error {
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(content)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("crontab -: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
