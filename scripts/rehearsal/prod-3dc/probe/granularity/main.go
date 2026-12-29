//go:build rehearsal

// Raw Cassandra model of where the compare-and-set of a publication sits, with no SesameFS
// involved. Nine writers, three per DC, change nine different files as fast as they can:
//
//	org         each writer owns a row; all rows share one partition (libraries keyed by org)
//	library     each writer owns a partition (one library each, libraries keyed per library)
//	one-library all writers advance the same row (nine files of one library)
//	file+root   each writer advances its own file's partition, then the library's row
//	grouped     all writers share one library; each DC publishes its waiting writers in one CAS
//	one-writer  as grouped, but the first DC publishes for all three. The CAS is still global
//	            SERIAL, so a second publisher would be refused, not lose data. The others' trip
//	            to that DC is added as FORWARD_MS (80), since netem delays only Cassandra
//	one-by-one  one-writer without the grouping: one CAS per change. It tells apart what the
//	            single publisher gives and what the grouping gives
//	org-outcome as org, and after each error a SERIAL read of the writer's own row, which nobody
//	            else changes, says whether the failed change was applied. Only in MODES
//
// The conflict loop copies SesameFS: LOCAL_QUORUM read, CAS at SERIAL, 20 attempts with its
// backoff. It leaves out the lease, the identity claims, the blocks and the tree, so its rates
// are for comparing shapes with each other, never a forecast of uploads.
package main

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

const perDC = 3

var digits = regexp.MustCompile(`[0-9]+`)

func forwardDelay() time.Duration {
	ms, err := strconv.Atoi(os.Getenv("FORWARD_MS"))
	if err != nil {
		ms = 80
	}
	return time.Duration(ms) * time.Millisecond
}

var errExhausted = errors.New("conflict: 20 attempts exhausted")

// advance adds n to one counter row, as a HEAD publication does: read, CAS, retry on conflict.
func advance(s *gocql.Session, p, c string, n int) error {
	delay := 50 * time.Millisecond
	for attempt := 0; attempt < 20; attempt++ {
		var cur int
		if err := s.Query(`SELECT v FROM probe_gran WHERE p=? AND c=?`, p, c).Scan(&cur); err != nil {
			return fmt.Errorf("read: %w", err)
		}
		var old int
		ok, err := s.Query(`UPDATE probe_gran SET v=? WHERE p=? AND c=? IF v=?`, cur+n, p, c, cur).ScanCAS(&old)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		time.Sleep(delay + time.Duration(rand.Int63n(int64(25*time.Millisecond))))
		delay = min(2*delay, 400*time.Millisecond)
	}
	return errExhausted
}

// kind names the error the driver returned: SesameFS decides by it whether a failed HEAD
// update may have been published.
func kind(err error) string {
	var wt *gocql.RequestErrWriteTimeout
	var rt *gocql.RequestErrReadTimeout
	switch {
	case errors.As(err, &wt):
		return "write timeout " + wt.WriteType
	case errors.As(err, &rt):
		return "read timeout"
	}
	return fmt.Sprintf("%T", err)
}

// outcome reads the writer's own row after an error; mine is what it held before.
func outcome(s *gocql.Session, p, c string, mine *int) string {
	for try := 0; try < 5; try++ {
		var v int
		if s.Query(`SELECT v FROM probe_gran WHERE p=? AND c=?`, p, c).Consistency(gocql.Serial).Scan(&v) == nil {
			applied := v > *mine
			*mine = v
			if applied {
				return "APPLIED"
			}
			return "not applied"
		}
	}
	return "outcome not read"
}

type change struct{ done chan error }

// combine publishes the waiting changes, up to limit at a time, with one advance of the shared row.
func combine(s *gocql.Session, p string, in chan change, limit int) {
	for first := range in {
		batch := []change{first}
		for more := true; more && len(batch) < limit; {
			select {
			case c, open := <-in:
				if !open {
					more = false
					break
				}
				batch = append(batch, c)
			default:
				more = false
			}
		}
		err := advance(s, p, "head", len(batch))
		for _, c := range batch {
			c.done <- err
		}
	}
}

func main() {
	var ss []*gocql.Session
	for _, h := range strings.Split(os.Getenv("HOSTS"), ",") {
		kv := strings.SplitN(h, "=", 2)
		c := gocql.NewCluster(kv[1])
		c.Keyspace = "sesamefs"
		c.Authenticator = gocql.PasswordAuthenticator{Username: os.Getenv("APP_USER"), Password: os.Getenv("APP_PW")}
		c.Timeout = 25 * time.Second
		c.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.DCAwareRoundRobinPolicy(kv[0]))
		c.Consistency = gocql.LocalQuorum
		c.SerialConsistency = gocql.Serial
		s, err := c.CreateSession()
		if err != nil {
			fmt.Println("session:", err)
			os.Exit(1)
		}
		ss = append(ss, s)
	}
	if err := ss[0].Query(`CREATE TABLE IF NOT EXISTS probe_gran (p text, c text, v int, PRIMARY KEY (p, c))`).Exec(); err != nil {
		fmt.Println("ddl:", err)
		os.Exit(1)
	}
	time.Sleep(6 * time.Second)
	secs, _ := strconv.Atoi(os.Getenv("SECS"))
	failed := false
	modes := "org,library,one-library,file+root,grouped,one-writer,one-by-one"
	if m := os.Getenv("MODES"); m != "" {
		modes = m
	}
	for _, mode := range strings.Split(modes, ",") {
		if !run(ss, mode, time.Duration(secs)*time.Second) {
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func run(ss []*gocql.Session, mode string, length time.Duration) bool {
	base := fmt.Sprintf("%s-%d", mode, time.Now().UnixNano())
	own := func(w int) (string, string) {
		if strings.HasPrefix(mode, "org") {
			return base, fmt.Sprintf("w%d", w)
		}
		return fmt.Sprintf("%s-w%d", base, w), "own"
	}
	type key struct{ p, c string }
	// The rows whose sum must not be below what was acknowledged.
	counted := []key{{base, "head"}}
	rows := []key{{base, "head"}}
	for w := 0; w < perDC*len(ss); w++ {
		p, c := own(w)
		rows = append(rows, key{p, c})
	}
	if strings.HasPrefix(mode, "org") || mode == "library" {
		counted = rows[1:]
	}
	for _, k := range rows {
		if err := ss[0].Query(`INSERT INTO probe_gran (p,c,v) VALUES (?,?,0)`, k.p, k.c).Consistency(gocql.EachQuorum).Exec(); err != nil {
			fmt.Println(mode, "seed:", err)
			return false
		}
	}
	var mu sync.Mutex
	var lat []time.Duration
	errs := map[string]int{}
	var wg, combiners sync.WaitGroup
	start := time.Now()
	var queues []chan change
	single := mode == "one-writer" || mode == "one-by-one"
	limit := perDC * len(ss)
	if mode == "one-by-one" {
		limit = 1
	}
	for dc, s := range ss {
		in := make(chan change, perDC*len(ss))
		forward := time.Duration(0)
		if single && dc > 0 {
			in, forward = queues[0], forwardDelay()
		} else {
			queues = append(queues, in)
		}
		if mode == "grouped" || (single && dc == 0) {
			combiners.Add(1)
			go func() { defer combiners.Done(); combine(s, base, in, limit) }()
		}
		for i := 0; i < perDC; i++ {
			p, c := own(dc*perDC + i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				mine := 0
				for time.Since(start) < length {
					t := time.Now()
					var err error
					switch mode {
					case "org", "library":
						err = advance(s, p, c, 1)
					case "org-outcome":
						if err = advance(s, p, c, 1); err == nil {
							mine++
						} else {
							err = fmt.Errorf("%s: %w", outcome(s, p, c, &mine), err)
						}
					case "one-library":
						err = advance(s, base, "head", 1)
					case "file+root":
						if err = advance(s, p, c, 1); err == nil {
							err = advance(s, base, "head", 1)
						}
					case "grouped", "one-writer", "one-by-one":
						time.Sleep(forward)
						r := change{make(chan error, 1)}
						in <- r
						err = <-r.done
					}
					e := time.Since(t)
					mu.Lock()
					if err != nil {
						m := kind(err) + ": " + err.Error()
						errs[digits.ReplaceAllString(m[:min(len(m), 130)], "N")]++
					} else {
						lat = append(lat, e)
					}
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	for _, q := range queues {
		close(q)
	}
	combiners.Wait()
	elapsed := time.Since(start)
	total := 0
	for _, k := range counted {
		var v int
		if err := ss[0].Query(`SELECT v FROM probe_gran WHERE p=? AND c=?`, k.p, k.c).Consistency(gocql.Serial).Scan(&v); err != nil {
			fmt.Println(mode, "final read:", err)
			return false
		}
		total += v
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	q := func(f float64) time.Duration {
		if len(lat) == 0 {
			return 0
		}
		return lat[int(float64(len(lat)-1)*f)].Round(time.Millisecond)
	}
	ne := 0
	for _, n := range errs {
		ne += n
	}
	// A total below the acknowledgements proves a loss. The reverse proves nothing about each
	// change: one applied without an acknowledgement can hide one that was lost.
	short := total < len(lat)
	fmt.Printf("%-12s ok=%d failed=%d rate=%.1f/s p50=%v p95=%v max=%v counted=%d short=%v\n",
		mode, len(lat), ne, float64(len(lat))/elapsed.Seconds(), q(.5), q(.95), q(1), total, short)
	for m, n := range errs {
		fmt.Printf("    %dx %s\n", n, m)
	}
	return !short
}
