package vforward

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

func TestPublicAPIL2DUDPFlowAndIdleCleanup(t *testing.T) {
	backend := publicAPIStartUDPEcho(t)

	s, local := publicAPINewL2DUDP(t, L2D{
		BufSize:     2048,
		MaxConn:     32,
		IdleTimeout: 300 * time.Millisecond,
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

	c, err := net.Dial("udp", local.String())
	if err != nil {
		t.Fatalf("udp dial: %v", err)
	}
	defer c.Close()

	for i := 0; i < 32; i++ {
		payload := []byte(fmt.Sprintf("udp-flow-%03d", i))
		if err := c.SetDeadline(time.Now().Add(publicAPIWaitShort)); err != nil {
			t.Fatalf("set udp deadline: %v", err)
		}
		if _, err := c.Write(payload); err != nil {
			t.Fatalf("udp write #%d: %v", i, err)
		}

		buf := make([]byte, 2048)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("udp read #%d: %v", i, err)
		}
		if !bytes.Equal(buf[:n], payload) {
			t.Fatalf("udp echo #%d mismatch: got %q, want %q", i, buf[:n], payload)
		}
	}

	publicAPIWaitConnAtLeast(t, "L2D UDP", s.ConnNum, 1, publicAPIWaitShort)

	_ = c.Close()
	publicAPIWaitConnExact(t, "L2D UDP", s.ConnNum, 0, 6*time.Second)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D UDP StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPublicAPIL2DUDPConcurrentNoCrosstalk(t *testing.T) {
	const clients = 24

	backend := publicAPIStartUDPEcho(t)
	s, local := publicAPINewL2DUDP(t, L2D{
		BufSize:     2048,
		MaxConn:     clients,
		IdleTimeout: 250 * time.Millisecond,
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

			c, err := net.Dial("udp", local.String())
			if err != nil {
				errCh <- fmt.Errorf("udp client %d dial: %w", i, err)
				return
			}
			defer c.Close()

			token := []byte(fmt.Sprintf("udp-token-%03d", i))
			if err := c.SetDeadline(time.Now().Add(publicAPIWaitLong)); err != nil {
				errCh <- fmt.Errorf("udp client %d deadline: %w", i, err)
				return
			}
			if _, err := c.Write(token); err != nil {
				errCh <- fmt.Errorf("udp client %d write: %w", i, err)
				return
			}

			buf := make([]byte, 1024)
			n, err := c.Read(buf)
			if err != nil {
				errCh <- fmt.Errorf("udp client %d read: %w", i, err)
				return
			}
			if !bytes.Equal(buf[:n], token) {
				errCh <- fmt.Errorf("udp crosstalk: client %d got %q, want %q", i, buf[:n], token)
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}

	publicAPIWaitConnExact(t, "L2D UDP", s.ConnNum, 0, 10*time.Second)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D UDP StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
