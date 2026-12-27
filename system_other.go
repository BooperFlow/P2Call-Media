//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// startFile — файл автозапуска, который понимает рабочий стол.
func startFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", "app.p2call.media.plist")
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "autostart", "p2call-media.desktop")
}

func autostart() bool {
	_, err := os.Stat(startFile())
	return err == nil
}

func setAutostart(on bool) error {
	file := startFile()
	if file == "" {
		return errors.New("no home folder")
	}
	if !on {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	text := "[Desktop Entry]\nType=Application\nName=P2Call Media\nExec=\"" +
		strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", "$", `\$`, "%", "%%").Replace(self) + "\" background\n"
	if runtime.GOOS == "darwin" {
		escaped := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(self)
		text = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>app.p2call.media</string>
<key>ProgramArguments</key><array><string>` + escaped + `</string><string>background</string></array>
<key>RunAtLoad</key><true/></dict></plist>
`
	}
	return os.WriteFile(file, []byte(text), 0o644)
}

func allowFirewall() error { return nil }
func askFirewall()         {}
