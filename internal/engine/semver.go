package engine

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var reSemver = regexp.MustCompile(`v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?`)

// Semver represents a parsed semantic version (Major.Minor.Patch[-Prerelease]).
type Semver struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

func (v Semver) String() string {
	base := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Prerelease != "" {
		return base + "-" + v.Prerelease
	}
	return base
}

// ParseSemver extracts the first Major.Minor.Patch[-Prerelease] token from raw.
func ParseSemver(raw string) (Semver, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "dev") {
		return Semver{}, false
	}
	m := reSemver.FindStringSubmatch(s)
	if len(m) < 4 {
		return Semver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return Semver{}, false
	}
	var pre string
	if len(m) >= 5 {
		pre = m[4]
	}
	return Semver{
		Major:      maj,
		Minor:      min,
		Patch:      pat,
		Prerelease: pre,
	}, true
}

// IsStable reports whether raw parses as a semantic version without a prerelease suffix.
func IsStable(raw string) bool {
	v, ok := ParseSemver(raw)
	return ok && v.Prerelease == ""
}

// CompareSemver compares two version strings according to SemVer 2.0 precedence.
// It returns (-1, true) if a < b, (0, true) if a == b, (1, true) if a > b,
// or (0, false) when either input does not contain a valid semantic version.
func CompareSemver(a, b string) (int, bool) {
	va, okA := ParseSemver(a)
	vb, okB := ParseSemver(b)
	if !okA || !okB {
		return 0, false
	}
	if va.Major != vb.Major {
		return cmpInt(va.Major, vb.Major), true
	}
	if va.Minor != vb.Minor {
		return cmpInt(va.Minor, vb.Minor), true
	}
	if va.Patch != vb.Patch {
		return cmpInt(va.Patch, vb.Patch), true
	}
	return cmpPrerelease(va.Prerelease, vb.Prerelease), true
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpPrerelease(a, b string) int {
	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, errA := strconv.Atoi(pa[i])
		nb, errB := strconv.Atoi(pb[i])
		switch {
		case errA == nil && errB == nil:
			return cmpInt(na, nb)
		case errA == nil:
			return -1
		case errB == nil:
			return 1
		default:
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return cmpInt(len(pa), len(pb))
}

var secretEnvKeys = map[string]bool{
	"TELEGRAM_BOT_TOKEN":         true,
	"DISCORD_BOT_TOKEN":          true,
	"SLACK_BOT_TOKEN":            true,
	"SLACK_APP_TOKEN":            true,
	"FEISHU_APP_ID":              true,
	"FEISHU_APP_SECRET":          true,
	"FEISHU_BASE_URL":            true,
	"DINGTALK_CLIENT_ID":         true,
	"DINGTALK_APP_KEY":           true,
	"DINGTALK_CLIENT_SECRET":     true,
	"DINGTALK_APP_SECRET":        true,
	"DINGTALK_ROBOT_CODE":        true,
	"ALLOWED_USER_IDS":           true,
	"ALLOWED_USER_ID":            true,
	"DISCORD_ALLOWED_USER_IDS":   true,
	"DISCORD_ALLOWED_USER_ID":    true,
	"SLACK_ALLOWED_USER_IDS":     true,
	"SLACK_ALLOWED_USER_ID":      true,
	"FEISHU_ALLOWED_USER_IDS":    true,
	"FEISHU_ALLOWED_USER_ID":     true,
	"DINGTALK_ALLOWED_USER_IDS":  true,
	"DINGTALK_ALLOWED_USER_ID":   true,
	"ADMIN_USER_IDS":             true,
	"DISCORD_ADMIN_USER_IDS":     true,
	"SLACK_ADMIN_USER_IDS":       true,
	"FEISHU_ADMIN_USER_IDS":      true,
	"DINGTALK_ADMIN_USER_IDS":    true,
	"SLACK_ALLOWED_GROUP_IDS":    true,
	"FEISHU_ALLOWED_GROUP_IDS":   true,
	"DINGTALK_ALLOWED_GROUP_IDS": true,
	"BOT_ENV_FILE":               true,
}

// ScrubbedEnv strips bot tokens and allowlists before invoking external tools (npm, update, --version).
func ScrubbedEnv() []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+2)
	for _, kv := range raw {
		k, _, _ := strings.Cut(kv, "=")
		if secretEnvKeys[strings.ToUpper(k)] {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "NO_COLOR=1", "NPM_CONFIG_UPDATE_NOTIFIER=false")
}
