package vforward

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

func TestPublicAPIL2LExchangeMatrix(t *testing.T) {
	cases := []struct {
		name    string
		cfg     L2L
		payload []byte
	}{
		{
			name:    "tiny-buffer/1B",
			cfg:     L2L{BufSize: 32, MaxConn: 8},
			payload: publicAPIMakePayload(1, 11),
		},
		{
			name:    "tiny-buffer/1MiB",
			cfg:     L2L{BufSize: 32, MaxConn: 8},
			payload: publicAPIMakePayload(1<<20, 12),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s, a, b := publicAPINewL2L(t, tc.cfg, nil, nil)

			ctx, cancel := context.WithCancel(context.Background())
			startDone := make(chan error, 1)
			go func() {
				startDone <- s.StartContext(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				_ = s.Close()
			})

			ca := publicAPIDialTCP(t, a.String())
			defer ca.Close()

			cb := publicAPIDialTCP(t, b.String())
			defer cb.Close()

			publicAPIRoundTrip(t, ca, cb, tc.payload, publicAPIWaitLong)
			publicAPIRoundTrip(t, cb, ca, publicAPIMakePayload(len(tc.payload), 13), publicAPIWaitLong)

			_ = ca.Close()
			_ = cb.Close()

			publicAPIWaitConnExact(t, "L2L", s.ConnNum, 0, publicAPIWaitLong)

			cancel()
			if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2L StartContext"); err != nil {
				t.Fatalf("StartContext after cancel should return nil, got %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func publicAPIL2LEchoLoop(c net.Conn, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()

	buf := make([]byte, 4096)
	for {
		select {
		case <-stop:
			return
		default:
		}

		if err := c.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return
		}
		n, err := c.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
	}
}

func TestPublicAPIL2LConcurrentPairingNoCrosstalk(t *testing.T) {
	const peers = 16

	s, a, b := publicAPINewL2L(t, L2L{
		BufSize: 8 << 10,
		MaxConn: 64,
	}, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.StartContext(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = s.Close()
	})

	bConns := make([]net.Conn, 0, peers)
	t.Cleanup(func() {
		for _, c := range bConns {
			_ = c.Close()
		}
	})

	for i := 0; i < peers; i++ {
		c, err := publicAPIDialTCPE(b.String(), publicAPIWaitShort)
		if err != nil {
			t.Fatalf("B-side dial %d: %v", i, err)
		}
		bConns = append(bConns, c)
	}

	stop := make(chan struct{})
	var echoWG sync.WaitGroup
	for _, c := range bConns {
		c := c
		echoWG.Add(1)
		go publicAPIL2LEchoLoop(c, stop, &echoWG)
	}

	errCh := make(chan error, peers)
	var clientWG sync.WaitGroup
	for i := 0; i < peers; i++ {
		i := i
		clientWG.Add(1)
		go func() {
			defer clientWG.Done()

			c, err := publicAPIDialTCPE(a.String(), publicAPIWaitShort)
			if err != nil {
				errCh <- fmt.Errorf("A-side client %d dial: %w", i, err)
				return
			}
			defer c.Close()

			token := []byte(fmt.Sprintf("l2l-token-%03d", i))
			if err := publicAPIEchoOnce(c, token, publicAPIWaitLong); err != nil {
				errCh <- fmt.Errorf("A-side client %d echo: %w", i, err)
			}
		}()
	}

	clientWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}

	close(stop)
	for _, c := range bConns {
		_ = c.Close()
	}
	echoWG.Wait()

	publicAPIWaitConnExact(t, "L2L", s.ConnNum, 0, publicAPIWaitLong)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2L StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestPublicAPIL2LMaxConnCeiling 验证 MaxConn 是名副其实的「单侧上限」。
//
// 断言四件事：
//  1. 顺序拨号（A 侧先打满，B 侧再打满）时，2*maxConn 条连接都不被静默关闭；
//  2. 打满的 maxConn 对必须真能端到端转发数据（B 侧回声、A 侧收同一个 token）；
//  3. ConnNum 峰值不超过 MaxConn，稳态恰好等于 MaxConn；
//  4. 超限的第 maxConn+1 条必须被拒，而不是被 accept 后留在池里。
//
// 第 1 条是回归「A/B 共用单个连接池」缺陷的用例：旧实现把 ll.MaxConn 当作
// A+B 的总池预算，A 侧先占满后，B 侧连接会被 accept 后立刻关闭（客户端看到 EOF）。
func TestPublicAPIL2LMaxConnCeiling(t *testing.T) {
	const maxConn = 8
	const probeTimeout = 1500 * time.Millisecond

	s, a, b := publicAPINewL2L(t, L2L{
		BufSize: 4 << 10,
		MaxConn: maxConn,
	}, nil, nil)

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

	var conns []net.Conn
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})

	// 顺序拨号：先把 A 侧打满，再打满 B 侧。
	for i := 0; i < maxConn; i++ {
		c, err := publicAPIDialTCPE(a.String(), publicAPIWaitShort)
		if err != nil {
			t.Fatalf("A-side dial %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	for i := 0; i < maxConn; i++ {
		c, err := publicAPIDialTCPE(b.String(), publicAPIWaitShort)
		if err != nil {
			t.Fatalf("B-side dial %d: %v", i, err)
		}
		conns = append(conns, c)
	}

	// 断言 1：所有连接都必须仍被服务端持有。
	dropErrs := make(chan string, len(conns))
	var probeWG sync.WaitGroup
	for i, c := range conns {
		i, c := i, c
		probeWG.Add(1)
		go func() {
			defer probeWG.Done()
			if err := publicAPIConnAlive(c, probeTimeout); err != nil {
				dropErrs <- fmt.Sprintf("conn %d: %v", i, err)
			}
		}()
	}
	probeWG.Wait()
	close(dropErrs)
	for msg := range dropErrs {
		t.Errorf("connection dropped after limited dial: %s", msg)
	}
	if t.Failed() {
		t.Fatal("一侧打满不应导致另一侧连接被关闭")
	}

	// 断言 3（前半）：稳态配对数恰好等于 MaxConn。
	publicAPIWaitConnExact(t, "L2L pairs", s.ConnNum, maxConn, publicAPIWaitLong)

	// 断言 2：端到端转发。B 侧回声，A 侧发唯一 token 并收回同一个 token。
	// 每对独占一条 A 和一条 B，8 个 token 必然覆盖全部 16 条连接，因此这也证明了
	// 每条连接（两侧各 maxConn 条）都是真正可用的，没有配不上的孤儿。
	stop := make(chan struct{})
	var echoWG sync.WaitGroup
	for i := maxConn; i < len(conns); i++ {
		echoWG.Add(1)
		go publicAPIL2LEchoLoop(conns[i], stop, &echoWG)
	}
	// 提前 Fatalf 时也要收尾，且不能重复 close(stop)。
	var stopOnce sync.Once
	stopEcho := func() {
		stopOnce.Do(func() { close(stop) })
		echoWG.Wait()
	}
	t.Cleanup(stopEcho)

	for i := 0; i < maxConn; i++ {
		token := []byte(fmt.Sprintf("ceiling-token-%03d", i))
		if err := publicAPIEchoOnce(conns[i], token, publicAPIWaitLong); err != nil {
			t.Fatalf("pair %d echo: %v", i, err)
		}
	}

	// 断言 4：超限的那条必须被拒（accept 后立刻关闭），不能被留在池里。
	extra, err := publicAPIDialTCPE(a.String(), publicAPIWaitShort)
	if err != nil {
		t.Fatalf("over-limit dial: %v", err)
	}
	conns = append(conns, extra)
	if err := publicAPIConnClosed(extra, publicAPIWaitShort); err != nil {
		t.Fatalf("A-side connection beyond MaxConn=%d should be rejected: %v", maxConn, err)
	}

	// 断言 3（后半）：峰值不得超过 MaxConn。
	if peak := monitor.Stop(); peak > maxConn {
		t.Fatalf("L2L ConnNum peak=%d exceeded MaxConn=%d", peak, maxConn)
	}

	stopEcho()

	for _, c := range conns {
		_ = c.Close()
	}
	publicAPIWaitConnExact(t, "L2L", s.ConnNum, 0, publicAPIWaitLong)

	cancel()
	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2L StartContext"); err != nil {
		t.Fatalf("StartContext after cancel should return nil, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
