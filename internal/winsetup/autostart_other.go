//go:build !windows

package winsetup

import "errors"

type noopAutoStarter struct{}

// NewSystemAutoStarter returns a placeholder backend on non-Windows OSes.
func NewSystemAutoStarter() AutoStarter {
	return noopAutoStarter{}
}

func (noopAutoStarter) Set(entryName, exePath string, enable bool) error {
	if !enable {
		return nil
	}
	return errors.New("Windows 注册表开机自启动仅在 Windows 系统上可用")
}

func (noopAutoStarter) Get(entryName string) (string, bool, error) {
	return "", false, nil
}
