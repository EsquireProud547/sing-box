package libbox

import (
	"path/filepath"
	"testing"
)

func TestSetCommandSocketPathOverride(t *testing.T) {
	oldBasePath := sBasePath
	sBasePath = "/data/user/0/io.narabox.android/files"
	t.Cleanup(func() {
		SetCommandSocketPath("")
		sBasePath = oldBasePath
	})

	if got, want := commandSocketPath(), filepath.Join(sBasePath, "command.sock"); got != want {
		t.Fatalf("default command socket path = %q, want %q", got, want)
	}
	SetCommandSocketPath("/data/user/0/io.narabox.android/files/root-tun/command.sock")
	if got, want := commandSocketPath(), "/data/user/0/io.narabox.android/files/root-tun/command.sock"; got != want {
		t.Fatalf("overridden command socket path = %q, want %q", got, want)
	}
	SetCommandSocketPath("")
	if got, want := commandSocketPath(), filepath.Join(sBasePath, "command.sock"); got != want {
		t.Fatalf("restored command socket path = %q, want %q", got, want)
	}
}
