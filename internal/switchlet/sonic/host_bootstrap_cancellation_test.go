// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

func stalledQualificationRedis(t *testing.T, stallAt int32) (string, <-chan struct{}, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var pings atomic.Int32
	t.Cleanup(func() { unblock(); _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					count, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
					if err != nil {
						return
					}
					args := []string{}
					for i := 0; i < count; i++ {
						line, err = reader.ReadString('\n')
						if err != nil {
							return
						}
						size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "$")))
						if err != nil {
							return
						}
						raw := make([]byte, size+2)
						if _, err = io.ReadFull(reader, raw); err != nil {
							return
						}
						args = append(args, string(raw[:size]))
					}
					if len(args) == 0 {
						return
					}
					reply := "+OK\r\n"
					switch strings.ToLower(args[0]) {
					case "hello":
						reply = "-ERR unknown command 'hello'\r\n"
					case "ping":
						if pings.Add(1) == stallAt {
							close(entered)
							<-release
						}
						reply = "+PONG\r\n"
					case "eval":
						reply = "$2\r\n[]\r\n"
					}
					if _, err = io.WriteString(conn, reply); err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String(), entered, unblock
}

// A write that waits for Redis under the writer locks gives them up when it is
// canceled.
func TestCanceledRedisReleasesWriterLocks(t *testing.T) {
	for _, path := range []string{"constructor", "connection", "cached"} {
		t.Run(path, func(t *testing.T) {
			stallAt := int32(1)
			if path == "connection" {
				stallAt = 2
			}
			if path == "cached" {
				stallAt = 3
			}
			address, entered, unblock := stalledQualificationRedis(t, stallAt)
			root := t.TempDir()
			cfg := host.FleetRecoveryConfig()
			m := &SonicBackend{legacyVLANDir: filepath.Join(root, cfg.VLANJournalDir), legacyBreakoutDir: filepath.Join(root, cfg.BreakoutJournalDir), networkJournalDir: filepath.Join(root, cfg.NetworkJournalDir)}
			fence := &ArtifactWriterFence{backend: m}
			hostDir := filepath.Join(root, cfg.JournalDir)
			for _, dir := range []string{m.legacyVLANDir, m.legacyBreakoutDir, m.networkJournalDir, hostDir} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if dir != hostDir {
					if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			exclusive := func(ctx context.Context, fn func() error) error {
				return fence.WithMutation(ctx, func() error { return host.WithArtifactExclusion(ctx, hostDir, fn) })
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- exclusive(ctx, func() error {
					b, err := NewSonicRedisBackendContext(ctx, address)
					if err != nil {
						return err
					}
					defer func() {
						for _, client := range b.clientPool {
							_ = client.Close()
						}
					}()
					if path == "cached" {
						if _, _, err := b.vlanChangeSnapshot(ctx); err != nil {
							return err
						}
					}
					_, _, err = b.vlanChangeSnapshot(ctx)
					return err
				})
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				unblock()
				t.Fatal("qualification did not enter Redis")
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Error("canceled qualification succeeded")
				}
			case <-time.After(250 * time.Millisecond):
				t.Error("canceled Redis qualification retained writer/host locks")
				unblock()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("fixture failed to release qualification")
				}
			}
			second, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			if err := exclusive(second, func() error { return nil }); err != nil {
				t.Fatal(fmt.Errorf("second writer remained blocked: %w", err))
			}
		})
	}
}
