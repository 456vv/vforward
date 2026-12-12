package vforward

import (
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type publicAPID2DPairResult struct {
	ID   int64
	Got  string
	Want string
	Err  error
}

func publicAPIPublishD2DResult(ch chan<- publicAPID2DPairResult, res publicAPID2DPairResult) {
	select {
	case ch <- res:
	default:
	}
}

func publicAPIStartD2DPeerA(t testing.TB) (*net.TCPAddr, <-chan publicAPID2DPairResult) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("D2D peer A listen: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("unexpected D2D peer A addr: %T", ln.Addr())
	}
	t.Cleanup(func() { _ = ln.Close() })

	results := make(chan publicAPID2DPairResult, 128)
	var seq atomic.Int64

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go func(c net.Conn) {
				defer c.Close()

				id := seq.Add(1)
				msg := fmt.Sprintf("A%07d", id)
				want := fmt.Sprintf("B%07d", id)

				if err := c.SetDeadline(time.Now().Add(publicAPIWaitLong)); err != nil {
					publicAPIPublishD2DResult(results, publicAPID2DPairResult{ID: id, Want: want, Err: err})
					return
				}
				if _, err := c.Write([]byte(msg)); err != nil {
					publicAPIPublishD2DResult(results, publicAPID2DPairResult{ID: id, Want: want, Err: err})
					return
				}

				buf := make([]byte, len(want))
				_, err := io.ReadFull(c, buf)
				publicAPIPublishD2DResult(results, publicAPID2DPairResult{
					ID:   id,
					Got:  string(buf),
					Want: want,
					Err:  err,
				})
				if err != nil {
					return
				}

				// 保持连接存活，确保活跃配对数可以被 ConnNum 观察到。
				_ = c.SetDeadline(time.Time{})
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()

	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}, results
}

func publicAPIStartD2DPeerB(t testing.TB) *net.TCPAddr {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("D2D peer B listen: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("unexpected D2D peer B addr: %T", ln.Addr())
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(publicAPIWaitLong))

				msg := make([]byte, 8)
				if _, err := io.ReadFull(c, msg); err != nil {
					return
				}

				reply := append([]byte{'B'}, msg[1:]...)
				if _, err := c.Write(reply); err != nil {
					return
				}

				_ = c.SetDeadline(time.Time{})
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()

	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}
}

func TestPublicAPID2DPairIntegrityAndCeiling(t *testing.T) {
	cases := []struct {
		name  string
		pairs int
	}{
		{name: "one-pair", pairs: 1},
		{name: "four-pairs", pairs: 4},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			aAddr, aResults := publicAPIStartD2DPeerA(t)
			bAddr := publicAPIStartD2DPeerB(t)

			s := publicAPINewD2D(t, D2D{
				BufSize:     8 << 10,
				MaxConn:     tc.pairs,
				IdleConn:    1,
				DialTimeout: 2 * time.Second,
				TryTime:     10 * time.Millisecond,
			}, aAddr, bAddr, nil, nil)
			t.Cleanup(func() { _ = s.Close() })

			monitor := publicAPIStartConnMonitor(s.ConnNum)
			t.Cleanup(func() { monitor.Stop() })

			startDone := make(chan error, 1)
			go func() {
				startDone <- s.Start()
			}()

			seen := make(map[int64]bool, tc.pairs)
			results := make([]publicAPID2DPairResult, 0, tc.pairs)

			for len(results) < tc.pairs {
				select {
				case res := <-aResults:
					if res.Err != nil {
						t.Fatalf("D2D pair #%d failed: %v", res.ID, res.Err)
					}
					if res.Got != res.Want {
						t.Fatalf("D2D pair #%d got %q, want %q", res.ID, res.Got, res.Want)
					}
					if seen[res.ID] {
						t.Fatalf("D2D duplicate pair id=%d", res.ID)
					}
					seen[res.ID] = true
					results = append(results, res)

				case err := <-startDone:
					t.Fatalf("D2D Start exited before Close, err=%v", err)

				case <-time.After(publicAPIWaitLong):
					t.Fatalf("timeout waiting for %d D2D pairs, got %d; ConnNum=%d",
						tc.pairs, len(results), s.ConnNum())
				}
			}

			publicAPIWaitConnExact(t, "D2D", s.ConnNum, tc.pairs, publicAPIWaitLong)

			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "D2D Start"); err != nil {
				t.Fatalf("D2D Start should return nil after Close, got %v", err)
			}

			publicAPIWaitConnExact(t, "D2D", s.ConnNum, 0, publicAPIWaitLong)

			peak := monitor.Stop()
			if peak > tc.pairs {
				t.Fatalf("D2D ConnNum peak=%d exceeded MaxConn=%d", peak, tc.pairs)
			}
		})
	}
}
