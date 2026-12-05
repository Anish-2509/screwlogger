//go:build windows

package agent

import (
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
)

// ProbeShares returns a human-readable snapshot of what the share watcher can
// currently see: every logical drive and its type, and the letter-less UNC
// network connections. It is printed by `agent -shares-probe` to diagnose why a
// destination is or is not being watched — run it with the network location
// open in Explorer.
func ProbeShares() string {
	var b strings.Builder

	b.WriteString("== Logical drives (letter -> type) ==\n")
	if mask, err := windows.GetLogicalDrives(); err == nil {
		for i := 0; i < 26; i++ {
			if mask&(1<<uint(i)) == 0 {
				continue
			}
			root := string(rune('A'+i)) + `:\`
			p, _ := windows.UTF16PtrFromString(root)
			fmt.Fprintf(&b, "  %s  %s\n", root, driveTypeName(windows.GetDriveType(p)))
		}
	} else {
		fmt.Fprintf(&b, "  GetLogicalDrives error: %v\n", err)
	}

	b.WriteString("== Letter-less UNC connections (NetUseEnum) ==\n")
	uncs := connectedUNCPaths()
	if len(uncs) == 0 {
		b.WriteString("  (none found — open the \\\\server\\share in Explorer first)\n")
	}
	for _, u := range uncs {
		if err := tryOpenDir(u); err != nil {
			fmt.Fprintf(&b, "  %s  -> CANNOT OPEN: %v\n", u, err)
		} else {
			fmt.Fprintf(&b, "  %s  -> open OK (watchable)\n", u)
		}
	}

	b.WriteString("== Network watcher would watch ==\n")
	roots := (&driveWatcher{driveType: windows.DRIVE_REMOTE}).currentRoots()
	if len(roots) == 0 {
		b.WriteString("  (nothing)\n")
	}
	for r := range roots {
		fmt.Fprintf(&b, "  %s\n", r)
	}
	return b.String()
}

func driveTypeName(t uint32) string {
	switch t {
	case windows.DRIVE_REMOVABLE:
		return "REMOVABLE (usb)"
	case windows.DRIVE_FIXED:
		return "FIXED"
	case windows.DRIVE_REMOTE:
		return "REMOTE (network)"
	case windows.DRIVE_CDROM:
		return "CDROM"
	case windows.DRIVE_RAMDISK:
		return "RAMDISK"
	case windows.DRIVE_NO_ROOT_DIR:
		return "NO_ROOT_DIR"
	default:
		return fmt.Sprintf("UNKNOWN (%d)", t)
	}
}

// tryOpenDir opens path the way the watcher would, to confirm it is watchable.
func tryOpenDir(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	windows.CloseHandle(h)
	return nil
}
