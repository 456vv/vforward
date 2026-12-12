package vforward

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func publicAPIStartSpeaker(t testing.TB, greeting string) (*net.TCPAddr, <-chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("speaker listen: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("unexpected speaker addr: %T", ln.Addr())
	}
	t.Cleanup(func() { _ = ln.Close() })

	got := make(chan string, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(publicAPIWaitLong))

				if _, err := c.Write([]byte(greeting)); err != nil {
					return
				}

				buf := make([]byte, len(greeting))
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}

				select {
				case got <- string(buf):
				default:
				}
			}(c)
		}
	}()

	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}, got
}

func TestPublicAPIComposeL2DChain(t *testing.T) {
	backend := publicAPIStartTCPEcho(t)

	hop2, mid := publicAPINewL2DTCP(t, L2D{
		BufSize:     8 << 10,
		MaxConn:     16,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
		IdleConn:    5,
	}, backend, nil, nil)

	hop1, front := publicAPINewL2DTCP(t, L2D{
		BufSize:     8 << 10,
		MaxConn:     16,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
		IdleConn:    3,
	}, mid, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	done1 := make(chan error, 1)

	go func() {
		done2 <- hop2.StartContext(ctx)
	}()
	go func() {
		done1 <- hop1.StartContext(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		_ = hop1.Close()
		_ = hop2.Close()
	})

	c := publicAPIDialTCP(t, front.String())
	publicAPIMustEcho(t, c, publicAPIMakePayload(128<<10, 21), publicAPIWaitLong)
	_ = c.Close()

	select {
	case err := <-done1:
		t.Fatalf("hop1 StartContext exited before Close, err=%v", err)
	case err := <-done2:
		t.Fatalf("hop2 StartContext exited before Close, err=%v", err)
	default:
	}

	cancel()
	if err := publicAPIWaitDone(t, done1, publicAPIWaitLong, "hop1 StartContext"); err != nil {
		t.Fatalf("hop1 StartContext after cancel should return nil, got %v", err)
	}
	if err := publicAPIWaitDone(t, done2, publicAPIWaitLong, "hop2 StartContext"); err != nil {
		t.Fatalf("hop2 StartContext after cancel should return nil, got %v", err)
	}

	if err := hop1.Close(); err != nil {
		t.Fatalf("hop1 Close: %v", err)
	}
	if err := hop2.Close(); err != nil {
		t.Fatalf("hop2 Close: %v", err)
	}

	// 再断言两端归零
	publicAPIWaitConnExact(t, "hop1", hop1.ConnNum, 0, publicAPIWaitLong)
	publicAPIWaitConnExact(t, "hop2", hop2.ConnNum, 0, publicAPIWaitLong)
}

func TestPublicAPIComposeD2DThroughL2D(t *testing.T) {
	const greeting = "HELLO-THROUGH-D2D-L2D"

	echoBackend := publicAPIStartTCPEcho(t)

	l2d, front := publicAPINewL2DTCP(t, L2D{
		BufSize:     8 << 10,
		MaxConn:     8,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
	}, echoBackend, nil, nil)

	speakerAddr, got := publicAPIStartSpeaker(t, greeting)

	d2d := publicAPINewD2D(t, D2D{
		BufSize:     8 << 10,
		MaxConn:     1,
		IdleConn:    1,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
	}, speakerAddr, front, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	d2dDone := make(chan error, 1)
	l2dDone := make(chan error, 1)

	go func() {
		d2dDone <- d2d.StartContext(ctx)
	}()
	go func() {
		l2dDone <- l2d.StartContext(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		_ = d2d.Close()
		_ = l2d.Close()
	})

waitSpeaker:
	for {
		select {
		case v := <-got:
			if v != greeting {
				t.Fatalf("speaker got %q, want %q", v, greeting)
			}
			break waitSpeaker

		case err := <-d2dDone:
			t.Fatalf("D2D StartContext exited before Close, err=%v", err)

		case err := <-l2dDone:
			t.Fatalf("L2D StartContext exited before Close, err=%v", err)

		case <-time.After(publicAPIWaitLong):
			t.Fatalf("timeout waiting for composed D2D+L2D greeting; d2d ConnNum=%d l2d ConnNum=%d",
				d2d.ConnNum(), l2d.ConnNum())
		}
	}

	if err := d2d.Close(); err != nil {
		t.Fatalf("D2D Close: %v", err)
	}
	if err := l2d.Close(); err != nil {
		t.Fatalf("L2D Close: %v", err)
	}

	if err := publicAPIWaitDone(t, d2dDone, publicAPIWaitLong, "D2D StartContext"); err != nil {
		t.Fatalf("D2D StartContext should return nil after Close, got %v", err)
	}
	if err := publicAPIWaitDone(t, l2dDone, publicAPIWaitLong, "L2D StartContext"); err != nil {
		t.Fatalf("L2D StartContext should return nil after Close, got %v", err)
	}

	publicAPIWaitConnExact(t, "D2D", d2d.ConnNum, 0, publicAPIWaitLong)
	publicAPIWaitConnExact(t, "L2D", l2d.ConnNum, 0, publicAPIWaitLong)
}
