package vforward

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func TestPublicAPIL2DTCPEchoMatrix(t *testing.T) {
	backend := publicAPIStartTCPEcho(t)

	cases := []struct {
		name    string
		cfg     L2D
		payload []byte
	}{
		{
			name:    "default-buffer/1B",
			cfg:     L2D{MaxConn: 8, DialTimeout: 2 * time.Second, TryTime: 10 * time.Millisecond},
			payload: publicAPIMakePayload(1, 1),
		},
		{
			name:    "tiny-buffer/64KiB",
			cfg:     L2D{BufSize: 32, MaxConn: 8, DialTimeout: 2 * time.Second, TryTime: 10 * time.Millisecond},
			payload: publicAPIMakePayload(64<<10, 2),
		},
		{
			name:    "64KiB-buffer/1MiB",
			cfg:     L2D{BufSize: 64 << 10, MaxConn: 8, DialTimeout: 2 * time.Second, TryTime: 10 * time.Millisecond},
			payload: publicAPIMakePayload(1<<20, 3),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s, local := publicAPINewL2DTCP(t, tc.cfg, backend, nil, nil)

			ctx, cancel := context.WithCancel(context.Background())
			startDone := make(chan error, 1)
			go func() {
				startDone <- s.StartContext(ctx)
			}()

			t.Cleanup(func() {
				cancel()
				_ = s.Close()
			})

			c := publicAPIDialTCP(t, local.String())
			publicAPIMustEcho(t, c, tc.payload, publicAPIWaitLong)
			_ = c.Close()

			publicAPIWaitConnExact(t, "L2D", s.ConnNum, 0, publicAPIWaitLong)

			cancel()
			if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D StartContext"); err != nil {
				t.Fatalf("StartContext after cancel should return nil, got %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func TestPublicAPIL2DTCPConcurrentIntegrity(t *testing.T) {
	const (
		clients = 32
		maxConn = 64
	)

	backend := publicAPIStartTCPEcho(t)
	s, local := publicAPINewL2DTCP(t, L2D{
		BufSize:     16 << 10,
		MaxConn:     maxConn,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
	}, backend, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.StartContext(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		_ = s.Close()
	})

	errCh := make(chan error, clients)
	var wg sync.WaitGroup

	for i := 0; i < clients; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()

			c, err := publicAPIDialTCPE(local.String(), publicAPIWaitShort)
			if err != nil {
				errCh <- fmt.Errorf("client %d dial: %w", i, err)
				return
			}
			defer c.Close()

			payload := publicAPIMakePayload(2<<10+i*37, int64(i))
			if err := publicAPIEchoOnce(c, payload, publicAPIWaitLong); err != nil {
				errCh <- fmt.Errorf("client %d echo: %w", i, err)
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}

	publicAPIWaitConnExact(t, "L2D", s.ConnNum, 0, publicAPIWaitLong)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPublicAPIL2DTCPHalfClose(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("backend listen: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })

	backendDone := make(chan error, 1)
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(publicAPIWaitLong))

				req, err := io.ReadAll(c)
				if len(req) == 0 {
					return
				}
				if err != nil {
					backendDone <- fmt.Errorf("backend read error: %w", err)
					return
				}
				if string(req) != "REQUEST" {
					backendDone <- fmt.Errorf("backend got %q, want REQUEST", req)
					return
				}
				if _, err := c.Write([]byte("RESPONSE")); err != nil {
					backendDone <- fmt.Errorf("backend write response: %w", err)
					return
				}
				backendDone <- nil
			}(c)
		}
	}()

	s, local := publicAPINewL2DTCP(t, L2D{
		BufSize:     4 << 10,
		MaxConn:     8,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
	}, backend.Addr(), nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.StartContext(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = s.Close()
	})

	c := publicAPIDialTCP(t, local.String())
	defer c.Close()

	if _, err := c.Write([]byte("REQUEST")); err != nil {
		t.Fatalf("client write request: %v", err)
	}
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		t.Fatalf("dial result is not *net.TCPConn: %T", c)
	}
	if err := tcp.CloseWrite(); err != nil {
		t.Fatalf("client CloseWrite: %v", err)
	}

	data, err := publicAPIReadAll(c, publicAPIWaitLong)
	if err != nil {
		t.Fatalf("client read after half-close: %v", err)
	}
	if string(data) != "RESPONSE" {
		t.Fatalf("half-close response truncated: got %q, want RESPONSE", data)
	}

	select {
	case err := <-backendDone:
		if err != nil {
			t.Fatalf("backend: %v", err)
		}
	case <-time.After(publicAPIWaitLong):
		t.Fatalf("backend did not observe propagated half-close")
	}

	publicAPIWaitConnExact(t, "L2D", s.ConnNum, 0, publicAPIWaitLong)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPublicAPIL2DTCPMaxConnCeiling(t *testing.T) {
	const maxConn = 4

	backend := publicAPIStartTCPEcho(t)
	s, local := publicAPINewL2DTCP(t, L2D{
		BufSize:     4 << 10,
		MaxConn:     maxConn,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
	}, backend, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.StartContext(ctx)
	}()

	monitor := publicAPIStartConnMonitor(s.ConnNum)
	t.Cleanup(func() {
		monitor.Stop()
		cancel()
		_ = s.Close()
	})

	var clients []net.Conn
	t.Cleanup(func() {
		for _, c := range clients {
			_ = c.Close()
		}
	})

	for i := 0; i < maxConn*4; i++ {
		c, err := publicAPIDialTCPE(local.String(), publicAPIWaitShort)
		if err != nil {
			t.Fatalf("client %d dial: %v", i, err)
		}
		clients = append(clients, c)
	}

	publicAPIWaitConnExact(t, "L2D", s.ConnNum, maxConn, publicAPIWaitShort)
	time.Sleep(20 * time.Millisecond)

	peak := monitor.Stop()
	if peak > maxConn {
		t.Fatalf("ConnNum peak=%d exceeded MaxConn=%d", peak, maxConn)
	}

	for _, c := range clients {
		_ = c.Close()
	}
	publicAPIWaitConnExact(t, "L2D", s.ConnNum, 0, publicAPIWaitLong)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
