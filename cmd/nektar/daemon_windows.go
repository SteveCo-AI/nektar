//go:build windows

package main

import (
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func detachCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		HideWindow:    true,
	}
}

var (
	kernel32DLL         = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleOutCP = kernel32DLL.NewProc("GetConsoleOutputCP")
)

// formatConsoleText falls back to clean ASCII on Windows non-UTF8 consoles (e.g. cp1252 / redirected
// PowerShell 5.1 pipes) so startup banners never render mojibake like `â•­â”€`.
func formatConsoleText(s string) string {
	cp, _, _ := procGetConsoleOutCP.Call()
	if cp == 65001 {
		return s
	}
	r := strings.NewReplacer(
		"╭─", "+-",
		"╰─", "+-",
		"╭", "+",
		"╰", "+",
		"│", "|",
		"─", "-",
		"·", "*",
		"—", "--",
		"…", "...",
		"✓", "OK",
		"•", "*",
	)
	return r.Replace(s)
}
