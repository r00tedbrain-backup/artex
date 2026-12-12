package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapabilityPrivateAndPersistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.token")
	first, err := capability(path)
	if err != nil || len(first) != 64 {
		t.Fatal("failed to create a local capability")
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("capability is not private")
	}
	second, err := capability(path)
	if err != nil || first != second {
		t.Fatal("restarting the companion rotated the saved local capability")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := capability(path); err == nil {
		t.Fatal("publicly readable capability file accepted")
	}
}

func TestCapabilityRejectsCorruptOrLinkedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.token")
	if err := os.WriteFile(path, []byte("sk-synthetic-do-not-use"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := capability(path); err == nil {
		t.Fatal("corrupt token file accepted")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "sk-synthetic-do-not-use" {
		t.Fatal("corrupt token was silently overwritten")
	}
	link := filepath.Join(dir, "link.token")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := capability(link); err == nil {
		t.Fatal("symbolic link accepted as private capability file")
	}
}

func TestLauncherRejectsUnapprovedHomesBeforeExecuting(t *testing.T) {
	for _, home := range []string{"", "relative-home"} {
		var output bytes.Buffer
		err := run(context.Background(), []string{"-home", home, "-codex", "/does/not/run"}, &output, &output)
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Fatal("launcher did not reject an unapproved home")
		}
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err := run(context.Background(), []string{"-home", dir, "-codex", "/does/not/run"}, &output, &output)
	if err == nil || !strings.Contains(err.Error(), "private directory") {
		t.Fatal("launcher did not enforce a private dedicated home")
	}
}
