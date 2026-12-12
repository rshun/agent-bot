//go:build windows

package winsetup

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const winRunRegistryPath = `Software\Microsoft\Windows\CurrentVersion\Run`

type windowsAutoStarter struct{}

// NewSystemAutoStarter returns the Windows HKCU Run registry autostart backend.
// Using HKCU requires zero administrator / UAC elevation and launches silently at user sign-in.
func NewSystemAutoStarter() AutoStarter {
	return windowsAutoStarter{}
}

func (windowsAutoStarter) Set(entryName, exePath string, enable bool) error {
	entryName = strings.TrimSpace(entryName)
	if entryName == "" {
		return errors.New("autostart entry name is empty")
	}
	if enable {
		exePath = strings.TrimSpace(exePath)
		if exePath == "" {
			return errors.New("autostart executable path is empty")
		}
		k, _, err := registry.CreateKey(registry.CURRENT_USER, winRunRegistryPath, registry.SET_VALUE)
		if err != nil {
			return fmt.Errorf("打开注册表启动项失败: %w", err)
		}
		defer k.Close()
		val := fmt.Sprintf(`"%s"`, strings.Trim(exePath, `"`))
		if err := k.SetStringValue(entryName, val); err != nil {
			return fmt.Errorf("写入注册表自启动项失败: %w", err)
		}
		return nil
	}

	k, err := registry.OpenKey(registry.CURRENT_USER, winRunRegistryPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("打开注册表启动项失败: %w", err)
	}
	defer k.Close()
	if err := k.DeleteValue(entryName); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("移除注册表自启动项失败: %w", err)
	}
	return nil
}

func (windowsAutoStarter) Get(entryName string) (string, bool, error) {
	entryName = strings.TrimSpace(entryName)
	if entryName == "" {
		return "", false, nil
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, winRunRegistryPath, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	defer k.Close()
	val, _, err := k.GetStringValue(entryName)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.Trim(strings.TrimSpace(val), `"`), strings.TrimSpace(val) != "", nil
}
