// Command throttle is a TCP proxy that limits every connection on its own.
//
// It stands in for the home ISP: the line is fast, but every identifiable
// long-lived flow is squeezed to a few megabits. Because the limit is per
// connection, several parallel connections collect several allowances, which
// is exactly the property mptp is built around.
//
//	go run ./test/bench/throttle -listen 127.0.0.1:0 -target 10.90.0.2:19401 -mbps 3
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

var (
	listenAddr = flag.String("listen", "127.0.0.1:0", "address to listen on")
	targetAddr = flag.String("target", "", "address to forward to")
	mbps       = flag.Float64("mbps", 3, "megabits per second that every connection is limited to")
)

func main() {
	flag.Parse()
	if *targetAddr == "" {
		log.Fatal("no target given")
	}
	if *mbps <= 0 {
		log.Fatal("the limit must be positive")
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	// The address is printed with a marker so that a script can pick it up
	// without having to tell it apart from the log output.
	fmt.Printf("ADDR %s\n", ln.Addr().String())
	os.Stdout.Sync()

	bytesPerSec := int64(*mbps * 1e6 / 8)
	var conns atomic.Int64

	// How many bytes each connection has moved. It has to be visible while
	// the connection is still open, so a snapshot is printed periodically.
	live := &sync.Map{}
	go func() {
		for {
			time.Sleep(2 * time.Second)
			var total, max, upTotal, upMax int64
			var n int
			live.Range(func(_, v any) bool {
				n++
				st := v.(*connStat)
				d := atomic.LoadInt64(&st.down)
				u := atomic.LoadInt64(&st.up)
				total += d
				upTotal += u
				if d > max {
					max = d
				}
				if u > upMax {
					upMax = u
				}
				return true
			})
			if n > 0 {
				fmt.Printf("SNAP conns=%d down_total=%d down_max=%d up_total=%d up_max=%d\n",
					n, total, max, upTotal, upMax)
			}
		}
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		conns.Add(1)
		go func() {
			defer conn.Close()
			up, err := net.Dial("tcp", *targetAddr)
			if err != nil {
				return
			}
			defer up.Close()
			lim := newLimiter(bytesPerSec)
			var upBytes, downBytes int64
			stat := &connStat{}
			id := conns.Add(1)
			live.Store(id, stat)
			defer live.Delete(id)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				for {
					if copyLimitedChunk(up, conn, lim, stat, true) == 0 {
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				for {
					if copyLimitedChunk(conn, up, lim, stat, false) == 0 {
						return
					}
				}
			}()
			wg.Wait()
			// How many bytes each connection moved: direct evidence of how
			// many connections the data was actually spread over.
			fmt.Printf("CONN up=%d down=%d\n", atomic.LoadInt64(&upBytes), atomic.LoadInt64(&downBytes))
		}()
	}
}

// copyLimited copies from src to dst, letting no more than the limiter's
// rate through.
func copyLimited(dst io.Writer, src io.Reader, l *limiter) int64 {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if wait := l.reserve(n); wait > 0 {
				time.Sleep(wait)
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return total
			}
			total += int64(n)
		}
		if err != nil {
			return total
		}
	}
}

// connStat counts the bytes of one connection.
type connStat struct {
	down int64
	up   int64
}

// copyLimitedChunk copies one chunk and adds it to the counter.
func copyLimitedChunk(dst io.Writer, src io.Reader, l *limiter, stat *connStat, up bool) int64 {
	buf := make([]byte, 32*1024)
	n, err := src.Read(buf)
	if n > 0 {
		if wait := l.reserve(n); wait > 0 {
			time.Sleep(wait)
		}
		if _, werr := dst.Write(buf[:n]); werr != nil {
			return 0
		}
		if up {
			atomic.AddInt64(&stat.up, int64(n))
		} else {
			atomic.AddInt64(&stat.down, int64(n))
		}
		return int64(n)
	}
	if err != nil {
		return 0
	}
	return 1
}

// limiter is a token bucket over one connection.
type limiter struct {
	mu       sync.Mutex
	tokens   float64
	capacity float64
	rate     float64
	last     time.Time
}

func newLimiter(bytesPerSec int64) *limiter {
	rate := float64(bytesPerSec)
	return &limiter{
		tokens:   rate,
		capacity: rate / 2,
		rate:     rate,
		last:     time.Now(),
	}
}

// reserve takes n bytes from the bucket and returns how long the caller has
// to wait for them.
func (l *limiter) reserve(n int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.tokens += now.Sub(l.last).Seconds() * l.rate
	l.last = now
	if l.tokens > l.capacity {
		l.tokens = l.capacity
	}
	l.tokens -= float64(n)
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}
