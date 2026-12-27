package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	runKey   = `Software\Microsoft\Windows\CurrentVersion\Run`
	ruleName = "P2Call Media"
)

func autostart() bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	_, _, err = key.GetStringValue(ruleName)
	return err == nil
}

func setAutostart(on bool) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if !on {
		if err := key.DeleteValue(ruleName); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return key.SetStringValue(ruleName, `"`+self+`" background`)
}

// allowFirewall разрешает входящие пакеты именно этой программе. Нужны права администратора.
func allowFirewall() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	netsh := func(args ...string) error {
		command := exec.Command("netsh", append([]string{"advfirewall", "firewall"}, args...)...)
		command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return command.Run()
	}
	_ = netsh("delete", "rule", "name="+ruleName)
	return netsh("add", "rule", "name="+ruleName, "dir=in", "action=allow", "protocol=UDP",
		"program="+self, "enable=yes", "profile=any")
}

// askFirewall запускает себя же с правами администратора: Windows спросит согласия.
func askFirewall() {
	self, err := os.Executable()
	if err != nil {
		return
	}
	text := func(s string) *uint16 {
		p, _ := windows.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", ""))
		return p
	}
	_ = windows.ShellExecute(0, text("runas"), text(self), text("allow-firewall"), nil, windows.SW_HIDE)
}
