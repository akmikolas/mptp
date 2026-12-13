package server

import (
	"testing"
	"time"
)

// clientChannel builds a channel that belongs to the given bridge.
func clientChannel(id uint64, clientID string, rateMbps float64, rtt time.Duration) *Channel {
	ch := testChannel(id, rateMbps, rtt, 0)
	ch.clientID = clientID
	return ch
}

// 一个 relay 同时服务多个 bridge 时，选路必须只在该 listener 声明的那个
// 客户端的通道里挑。
//
// OPEN <proxy> 会发给通道对面的那台 bridge：如果挑到了别人家的通道，
// 那个 proxy 名字在那台机器上不存在，连接会被它直接拒掉（ERR unknown
// proxy），业务表现为「连上了但不通」。
func TestPickIsolatesClients(t *testing.T) {
	s := newTestServer()
	harbor := clientChannel(1, "harbor", 40, 20*time.Millisecond)
	pve := clientChannel(2, "pve", 80, 20*time.Millisecond) // 更快，但不能跨客户端抢
	s.addChannel(harbor)
	s.addChannel(pve)

	// harbor 的 listener 只能拿到 harbor 的通道，哪怕 pve 的更快。
	for i := 0; i < 5; i++ {
		ch, err := s.pick("harbor", time.Second)
		if err != nil {
			t.Fatalf("pick(harbor): %v", err)
		}
		if ch.clientID != "harbor" {
			t.Fatalf("pick(harbor) returned a %q channel", ch.clientID)
		}
		ch.streams.Add(-1) // 归还名额，下一轮还能再挑
	}

	ch, err := s.pick("pve", time.Second)
	if err != nil {
		t.Fatalf("pick(pve): %v", err)
	}
	if ch.clientID != "pve" {
		t.Fatalf("pick(pve) returned a %q channel", ch.clientID)
	}
}

// 没有任何通道的客户端必须超时，而不是借用别人的通道。
func TestPickUnknownClientHasNoChannels(t *testing.T) {
	s := newTestServer()
	s.addChannel(clientChannel(1, "harbor", 40, 20*time.Millisecond))

	if _, err := s.pick("gitlab", 50*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pick(unknown client) error = %v, want %v", err, ErrNoChannel)
	}
}

// 空的 client id 是旧的单客户端配置，必须继续可用。
func TestPickEmptyClientIDStillWorks(t *testing.T) {
	s := newTestServer()
	legacy := clientChannel(1, "", 40, 20*time.Millisecond)
	s.addChannel(legacy)

	ch, err := s.pick("", time.Second)
	if err != nil {
		t.Fatalf("pick(\"\"): %v", err)
	}
	if ch != legacy {
		t.Fatalf("picked channel %d, want %d", ch.id, legacy.id)
	}
}

// 条带化同样要隔离：pickMany 只能在同一个客户端的通道里凑宽度。
func TestPickManyIsolatesClients(t *testing.T) {
	s := newTestServer()
	s.addChannel(clientChannel(1, "harbor", 40, 20*time.Millisecond))
	s.addChannel(clientChannel(2, "pve", 40, 20*time.Millisecond))
	s.addChannel(clientChannel(3, "pve", 40, 20*time.Millisecond))

	// pve 有两条，够凑宽度 2。
	chans, err := s.pickMany("pve", 2, time.Second)
	if err != nil {
		t.Fatalf("pickMany(pve, 2): %v", err)
	}
	for _, ch := range chans {
		if ch.clientID != "pve" {
			t.Fatalf("pickMany(pve) returned a %q channel", ch.clientID)
		}
		ch.streams.Add(-1)
	}

	// harbor 只有一条，凑不出宽度 2，必须超时而不是去借 pve 的。
	if _, err := s.pickMany("harbor", 2, 100*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pickMany(harbor, 2) error = %v, want %v", err, ErrNoChannel)
	}
}

// 通道上记录的身份来自握手，不能被客户端配置之外的东西改写。
func TestChannelCarriesClientID(t *testing.T) {
	ch := clientChannel(1, "ragflow", 40, 20*time.Millisecond)
	if ch.clientID != "ragflow" {
		t.Fatalf("clientID = %q, want %q", ch.clientID, "ragflow")
	}
}

// pool_size 是每个客户端的上限，不是全局上限。
//
// 一个 relay 服务多个 bridge 时，如果上限是全局的，第一个连上的
// bridge 会占满整个池子，后面的 bridge 一条通道都建不起来 —— 它们
// 的 listener 会一直报「没有可用通道」。
func TestPoolLimitIsPerClient(t *testing.T) {
	s := newTestServer()
	s.cfg.PoolSize = 2

	// gitlab 先来，占满它自己的 2 条。
	for i := 0; i < 2; i++ {
		s.addChannel(clientChannel(uint64(i+1), "gitlab", 40, 20*time.Millisecond))
	}
	if n := s.clientChannelCountLocked("gitlab"); n != 2 {
		t.Fatalf("gitlab channels = %d, want 2", n)
	}

	// pve1 来了，它不该被 gitlab 占掉的池子挤掉。
	s.addChannel(clientChannel(3, "pve1", 40, 20*time.Millisecond))
	if n := s.clientChannelCountLocked("pve1"); n != 1 {
		t.Fatalf("pve1 channels = %d, want 1", n)
	}
	if n := s.clientChannelCountLocked("gitlab"); n != 2 {
		t.Fatalf("gitlab channels = %d, want 2 (unchanged)", n)
	}

	// pve1 再来一条，凑满自己的上限。
	s.addChannel(clientChannel(4, "pve1", 40, 20*time.Millisecond))
	if n := s.clientChannelCountLocked("pve1"); n != 2 {
		t.Fatalf("pve1 channels = %d, want 2", n)
	}

	// pve1 的第 3 条必须被拒。
	s.addChannel(clientChannel(5, "pve1", 40, 20*time.Millisecond))
	if n := s.clientChannelCountLocked("pve1"); n != 2 {
		t.Fatalf("pve1 channels = %d, want 2 (the third one must be dropped)", n)
	}
}
