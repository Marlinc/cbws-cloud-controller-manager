//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type sshKey struct {
	signer    ssh.Signer
	authorize string
}

func newSSHKey(t *testing.T) sshKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return sshKey{signer: signer, authorize: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))}
}

// dialSSH connects to addr, retrying until ctx is done. The machines are
// throwaway, so host keys are not checked.
func dialSSH(ctx context.Context, t *testing.T, addr, user string, key sshKey) *ssh.Client {
	t.Helper()
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key.signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	target := net.JoinHostPort(addr, "22")

	var lastErr error
	p := newProgress(t, "connecting to "+target)
	for {
		c, err := ssh.Dial("tcp", target, cfg)
		if err == nil {
			t.Cleanup(func() { c.Close() })
			return c
		}
		lastErr = err
		p.log(err)
		select {
		case <-ctx.Done():
			t.Fatalf("connecting to %s: %v", target, lastErr)
		case <-time.After(5 * time.Second):
		}
	}
}

// run runs a command and returns its combined output.
func run(c *ssh.Client, cmd string, stdin io.Reader) (string, error) {
	s, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	var out bytes.Buffer
	s.Stdout = &out
	s.Stderr = &out
	s.Stdin = stdin
	err = s.Run(cmd)
	if err != nil {
		return out.String(), fmt.Errorf("%q: %w\n%s", cmd, err, out.String())
	}
	return out.String(), nil
}

// runUntil runs cmd until it succeeds or ctx is done.
func runUntil(ctx context.Context, t *testing.T, c *ssh.Client, cmd string) string {
	t.Helper()
	var lastErr error
	p := newProgress(t, "waiting for "+cmd)
	for {
		out, err := run(c, cmd, nil)
		if err == nil {
			return out
		}
		lastErr = err
		p.log(err)
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", cmd, lastErr)
		case <-time.After(5 * time.Second):
		}
	}
}

// progress logs the state of a retry loop when it changes, and otherwise
// every 30s, so a slow step shows in the log instead of looking like a hang.
type progress struct {
	t       *testing.T
	what    string
	start   time.Time
	last    time.Time
	lastMsg string
}

func newProgress(t *testing.T, what string) *progress {
	return &progress{t: t, what: what, start: time.Now()}
}

func (p *progress) log(err error) {
	p.state(err.Error())
}

func (p *progress) state(msg string) {
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	if msg == p.lastMsg && time.Since(p.last) < 30*time.Second {
		return
	}
	p.last, p.lastMsg = time.Now(), msg
	p.t.Logf("%s (%s): %s", p.what, time.Since(p.start).Round(time.Second), msg)
}
