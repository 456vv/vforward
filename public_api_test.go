package vforward

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicAPIConstructorValidation(t *testing.T) {
	remote := publicAPILoopbackTCP(9)
	remote2 := publicAPILoopbackTCP(10)

	invalidLocal := publicAPIFreeTCPAddr(t)
	invalidA := publicAPIFreeTCPAddr(t)
	invalidB := publicAPIFreeTCPAddr(t)
	for invalidB.Port == invalidA.Port {
		invalidB = publicAPIFreeTCPAddr(t)
	}
	same := publicAPIFreeTCPAddr(t)

	cases := []struct {
		name    string
		wantErr bool
		build   func(testing.TB) (publicAPILifecycle, error)
	}{
		{
			name:    "L2D/a=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{}.New(nil, &Option{Remote: remote})
			},
		},
		{
			name:    "L2D/b=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{}.New(&Option{Local: invalidLocal}, nil)
			},
		},
		{
			name:    "L2D/a.Local=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{}.New(&Option{}, &Option{Remote: remote})
			},
		},
		{
			name:    "L2D/b.Remote=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{}.New(&Option{Local: invalidLocal}, &Option{})
			},
		},
		{
			name:    "L2D/MaxConn=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{MaxConn: -1}.New(&Option{Local: invalidLocal}, &Option{Remote: remote})
			},
		},
		{
			name:    "L2D/IdleConn=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{IdleConn: -1}.New(&Option{Local: invalidLocal}, &Option{Remote: remote})
			},
		},
		{
			name:    "L2D/IdleTimeout=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2D{IdleTimeout: -time.Second}.New(&Option{Local: invalidLocal}, &Option{Remote: remote})
			},
		},
		{
			name: "L2D/defaults-valid",
			build: func(t testing.TB) (publicAPILifecycle, error) {
				s, _ := publicAPINewL2DTCP(t, L2D{}, remote, nil, nil)
				return s, nil
			},
		},
		{
			name: "L2D/MaxConn=0-valid",
			build: func(t testing.TB) (publicAPILifecycle, error) {
				s, _ := publicAPINewL2DTCP(t, L2D{MaxConn: 0}, remote, nil, nil)
				return s, nil
			},
		},
		{
			name:    "L2L/a=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{}.New(nil, &Option{Local: invalidB})
			},
		},
		{
			name:    "L2L/b=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{}.New(&Option{Local: invalidA}, nil)
			},
		},
		{
			name:    "L2L/a.Local=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{}.New(&Option{}, &Option{Local: invalidB})
			},
		},
		{
			name:    "L2L/b.Local=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{}.New(&Option{Local: invalidA}, &Option{})
			},
		},
		{
			name:    "L2L/same-address",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{}.New(&Option{Local: same}, &Option{Local: same})
			},
		},
		{
			name:    "L2L/MaxConn=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{MaxConn: -1}.New(&Option{Local: invalidA}, &Option{Local: invalidB})
			},
		},
		{
			name:    "L2L/IdleConn=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{IdleConn: -1}.New(&Option{Local: invalidA}, &Option{Local: invalidB})
			},
		},
		{
			name:    "L2L/IdleTimeout=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return L2L{IdleTimeout: -time.Second}.New(&Option{Local: invalidA}, &Option{Local: invalidB})
			},
		},
		{
			name: "L2L/defaults-valid",
			build: func(t testing.TB) (publicAPILifecycle, error) {
				s, _, _ := publicAPINewL2L(t, L2L{}, nil, nil)
				return s, nil
			},
		},
		{
			name:    "D2D/a=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 1}.New(nil, &Option{Remote: remote2})
			},
		},
		{
			name:    "D2D/b=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 1}.New(&Option{Remote: remote}, nil)
			},
		},
		{
			name:    "D2D/a.Remote=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 1}.New(&Option{}, &Option{Remote: remote2})
			},
		},
		{
			name:    "D2D/b.Remote=nil",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 1}.New(&Option{Remote: remote}, &Option{})
			},
		},
		{
			name:    "D2D/MaxConn=0",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{}.New(&Option{Remote: remote}, &Option{Remote: remote2})
			},
		},
		{
			name:    "D2D/MaxConn=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: -1}.New(&Option{Remote: remote}, &Option{Remote: remote2})
			},
		},
		{
			name:    "D2D/IdleConn=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 1, IdleConn: -1}.New(&Option{Remote: remote}, &Option{Remote: remote2})
			},
		},
		{
			name:    "D2D/IdleTimeout=-1",
			wantErr: true,
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 1, IdleTimeout: -time.Second}.New(&Option{Remote: remote}, &Option{Remote: remote2})
			},
		},
		{
			name: "D2D/defaults-valid",
			build: func(testing.TB) (publicAPILifecycle, error) {
				return D2D{MaxConn: 2}.New(&Option{Remote: remote}, &Option{Remote: remote2})
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.build(t)

			if tc.wantErr {
				if err == nil {
					if s != nil {
						_ = s.Close()
					}
					t.Fatalf("expected error, got nil")
				}
				if !publicAPIIsNil(s) {
					_ = s.Close()
					t.Fatalf("constructor returned non-nil swap together with error: %v", err)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if s == nil {
				t.Fatalf("constructor returned nil swap without error")
			}
			t.Cleanup(func() { _ = s.Close() })

			if got := s.ConnNum(); got != 0 {
				t.Fatalf("new swap ConnNum=%d, want 0", got)
			}
		})
	}
}

func TestPublicAPILifecycleAndConcurrentStartClose(t *testing.T) {
	for _, tc := range publicAPILifecycleCases() {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s, smoke := tc.build(t)
			t.Cleanup(func() { _ = s.Close() })

			if got := s.ConnNum(); got != 0 {
				t.Fatalf("initial ConnNum=%d, want 0", got)
			}

			const starters = 16
			startGate := make(chan struct{})
			startResults := make(chan error, starters)

			var startWG sync.WaitGroup
			startWG.Add(starters)
			for i := 0; i < starters; i++ {
				go func() {
					defer startWG.Done()
					<-startGate
					startResults <- s.Start()
				}()
			}
			close(startGate)

			smoke(t)

			const closers = 32
			closeGate := make(chan struct{})
			closeResults := make(chan error, closers)

			var closeWG sync.WaitGroup
			closeWG.Add(closers)
			for i := 0; i < closers; i++ {
				go func() {
					defer closeWG.Done()
					<-closeGate
					closeResults <- s.Close()
				}()
			}
			close(closeGate)
			closeWG.Wait()

			for i := 0; i < closers; i++ {
				if err := <-closeResults; err != nil {
					t.Errorf("concurrent Close should be idempotent and return nil: %v", err)
				}
			}

			startWG.Wait()
			close(startResults)

			var nilStarts, errStarts int
			for err := range startResults {
				if err == nil {
					nilStarts++
				} else {
					errStarts++
				}
			}

			if nilStarts != 1 {
				t.Errorf("exactly one Start should win, got nil=%d err=%d", nilStarts, errStarts)
			}
			if errStarts != starters-1 {
				t.Errorf("expected %d Start errors, got %d", starters-1, errStarts)
			}

			publicAPIWaitConnExact(t, tc.name, s.ConnNum, 0, publicAPIWaitLong)

			if err := s.Start(); err == nil {
				t.Errorf("Start after Close must fail, got nil")
			}
			if err := s.Close(); err != nil {
				t.Errorf("Close after Close must return nil, got %v", err)
			}
		})
	}
}

func TestPublicAPIStartContextCancelAndRestart(t *testing.T) {
	for _, tc := range publicAPILifecycleCases() {
		if !tc.restart {
			continue
		}

		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s, smoke := tc.build(t)
			t.Cleanup(func() { _ = s.Close() })

			preCtx, preCancel := context.WithCancel(context.Background())
			preCancel()
			if err := s.StartContext(preCtx); err == nil {
				t.Fatalf("StartContext with already-canceled context must fail")
			}

			for round := 1; round <= 2; round++ {
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() {
					done <- s.StartContext(ctx)
				}()

				// L2D/L2L 的 smoke 必须经过 StartContext 启动后的转发路径，
				// 因此这里不再依赖 sleep 来猜测 StartContext 是否已进入运行。
				smoke(t)

				select {
				case err := <-done:
					cancel()
					t.Fatalf("%s round %d: StartContext returned before cancel, err=%v", tc.name, round, err)
				default:
				}

				cancel()

				if err := publicAPIWaitDone(t, done, publicAPIWaitLong, tc.name+" StartContext cancel"); err != nil {
					t.Fatalf("%s round %d: context cancel should return nil, got %v", tc.name, round, err)
				}
			}

			if err := s.Close(); err != nil {
				t.Fatalf("final Close: %v", err)
			}
			publicAPIWaitConnExact(t, tc.name, s.ConnNum, 0, publicAPIWaitLong)
		})
	}
}

func TestPublicAPID2DStartContextCancel(t *testing.T) {
	a := publicAPIStartTCPEcho(t)
	b := publicAPIStartTCPEcho(t)

	s := publicAPINewD2D(t, D2D{
		BufSize:     8 << 10,
		MaxConn:     1,
		IdleConn:    1,
		DialTimeout: 2 * time.Second,
		TryTime:     10 * time.Millisecond,
	}, a, b, nil, nil)
	t.Cleanup(func() { _ = s.Close() })

	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := s.StartContext(preCtx); err == nil {
		t.Fatalf("D2D StartContext with already-canceled context must fail")
	}

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.StartContext(ctx)
	}()

	publicAPIWaitConnAtLeast(t, "D2D", s.ConnNum, 1, publicAPIWaitShort)

	select {
	case err := <-startDone:
		cancel()
		t.Fatalf("D2D StartContext returned before cancel, err=%v", err)
	default:
	}

	cancel()

	if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "D2D StartContext cancel"); err != nil {
		t.Fatalf("D2D context cancel should return nil, got %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("D2D Close: %v", err)
	}
	publicAPIWaitConnExact(t, "D2D", s.ConnNum, 0, publicAPIWaitLong)
}

func TestPublicAPIVerifyRejectsConnections(t *testing.T) {
	t.Run("L2D/inbound", func(t *testing.T) {
		backend := publicAPIStartTCPEcho(t)

		var called atomic.Bool
		verify := func(net.Conn) bool {
			called.Store(true)
			return false
		}

		s, local := publicAPINewL2DTCP(t, L2D{
			BufSize:     4 << 10,
			MaxConn:     4,
			DialTimeout: 2 * time.Second,
			TryTime:     10 * time.Millisecond,
		}, backend, verify, nil)
		t.Cleanup(func() { _ = s.Close() })

		startDone := make(chan error, 1)
		go func() { startDone <- s.Start() }()

		c := publicAPIDialTCP(t, local.String())
		defer c.Close()

		publicAPIWaitFor(t, publicAPIWaitShort, "L2D inbound Verify callback", called.Load)

		if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatalf("inbound connection should be rejected and closed")
		}

		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2D Start"); err != nil {
			t.Fatalf("Start should return nil after Close, got %v", err)
		}
		publicAPIWaitConnExact(t, "L2D", s.ConnNum, 0, publicAPIWaitLong)
	})

	t.Run("L2L/inbound", func(t *testing.T) {
		var called atomic.Bool
		verify := func(net.Conn) bool {
			called.Store(true)
			return false
		}

		s, a, _ := publicAPINewL2L(t, L2L{
			BufSize: 4 << 10,
			MaxConn: 8,
		}, verify, nil)
		t.Cleanup(func() { _ = s.Close() })

		startDone := make(chan error, 1)
		go func() { startDone <- s.Start() }()

		c := publicAPIDialTCP(t, a.String())
		defer c.Close()

		publicAPIWaitFor(t, publicAPIWaitShort, "L2L inbound Verify callback", called.Load)

		if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatalf("L2L inbound connection should be rejected and closed")
		}

		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "L2L Start"); err != nil {
			t.Fatalf("Start should return nil after Close, got %v", err)
		}
		publicAPIWaitConnExact(t, "L2L", s.ConnNum, 0, publicAPIWaitLong)
	})

	t.Run("D2D/outbound", func(t *testing.T) {
		a := publicAPIStartTCPEcho(t)
		b := publicAPIStartTCPEcho(t)

		var called atomic.Bool
		verify := func(net.Conn) bool {
			called.Store(true)
			return false
		}

		s := publicAPINewD2D(t, D2D{
			BufSize:     4 << 10,
			MaxConn:     1,
			IdleConn:    1,
			DialTimeout: 2 * time.Second,
			TryTime:     10 * time.Millisecond,
		}, a, b, nil, verify)
		t.Cleanup(func() { _ = s.Close() })

		startDone := make(chan error, 1)
		go func() { startDone <- s.Start() }()

		publicAPIWaitFor(t, publicAPIWaitShort, "D2D outbound Verify callback", called.Load)

		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := publicAPIWaitDone(t, startDone, publicAPIWaitLong, "D2D Start"); err != nil {
			t.Fatalf("Start should return nil after Close, got %v", err)
		}
		publicAPIWaitConnExact(t, "D2D", s.ConnNum, 0, publicAPIWaitLong)
	})
}
