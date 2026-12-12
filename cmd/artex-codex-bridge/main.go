// artex-codex-bridge launches the official, capability-authenticated app-server
// against a dedicated Codex home. It does not import or export OpenAI tokens.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/codexlocal"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("artex-codex-bridge", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	home := flags.String("home", "", "existing private, dedicated CODEX_HOME; first sign in there with codex login")
	binary := flags.String("codex", "/opt/homebrew/bin/codex", "absolute path to official Codex "+codexlocal.Version)
	port := flags.Int("port", 8805, "local app-server port (bound only to 127.0.0.1)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*home) || !filepath.IsAbs(*binary) ||
		*port < 1 || *port > 65535 {
		return errors.New("provide an absolute -home, an absolute -codex executable, and a valid -port")
	}
	info, err := os.Lstat(*home)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("the dedicated Codex home must be an existing private directory (0700)")
	}
	env := []string{"CODEX_HOME=" + *home}
	for _, name := range []string{"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "SystemRoot", "WINDIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	check := exec.CommandContext(checkCtx, *binary, "--version")
	check.Env = env
	version, err := check.Output()
	cancel()
	if err != nil || strings.TrimSpace(string(version)) != "codex-cli "+codexlocal.Version {
		return errors.New("this bridge requires official Codex " + codexlocal.Version + "; no executable was installed or updated")
	}
	tokenPath := filepath.Join(*home, "artex-local-connection.token")
	token, err := capability(tokenPath)
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp("", "artex-codex-empty-")
	if err != nil {
		return errors.New("could not create the empty app-server working directory")
	}
	defer os.Remove(scratch) // only the empty directory; never remove generated contents recursively
	nativeArgs := codexlocal.NativeOverrides()
	nativeArgs = append(nativeArgs, "app-server", "--strict-config",
		"--listen", "ws://127.0.0.1:"+strconv.Itoa(*port),
		"--ws-auth", "capability-token", "--ws-token-sha256", codexlocal.TokenHash(token))
	cmd := exec.CommandContext(ctx, *binary, nativeArgs...)
	cmd.Env, cmd.Dir = env, scratch
	cmd.Stderr, cmd.Stdout = io.Discard, io.Discard
	fmt.Fprintf(out, "Starting official Codex %s on 127.0.0.1:%d.\n", codexlocal.Version, *port)
	fmt.Fprintf(out, "ARTEX provider: Codex (local ChatGPT session)\nURL for Docker Desktop: ws://host.docker.internal:%d\n", *port)
	fmt.Fprintf(out, "Local connection token: stored privately in %s (not an OpenAI API key).\n", tokenPath)
	fmt.Fprintln(out, "Select a model advertised for Daybreak Blue, for example gpt-6-sol. Keep this companion running.")
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return errors.New("Codex app-server exited; check the dedicated login and that the local port is free (private diagnostics withheld)")
	}
	return nil
}

func capability(path string) (string, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return "", errors.New("local connection token file must be a private regular file (0600)")
		}
		file, err := os.Open(path)
		if err != nil {
			return "", errors.New("could not read the local connection token")
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, 66))
		token := strings.TrimSpace(string(raw))
		decoded, decodeErr := hex.DecodeString(token)
		if err != nil || decodeErr != nil || len(decoded) != 32 {
			return "", errors.New("invalid local connection token file; it was not overwritten")
		}
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("could not inspect the local connection token file")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", errors.New("could not generate a local connection token")
	}
	token := hex.EncodeToString(secret[:])
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", errors.New("could not create a fresh local connection token file")
	}
	_, writeErr := io.WriteString(file, token+"\n")
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return "", errors.New("could not save the local connection token")
	}
	return token, nil
}
