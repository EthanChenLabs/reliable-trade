// Command load generates simulated trades and verifies the recorded outcome against MySQL.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

var runPattern = regexp.MustCompile("^[a-z0-9][a-z0-9-]{3,31}$")

type attempt struct {
	Operation string        `json:"operation"`
	Elapsed   time.Duration `json:"elapsed_ns"`
	Status    int           `json:"http_status"` // 0 = transport or body read failure
}

type trade struct {
	Key       string        `json:"key"`
	Phase     string        `json:"phase"`
	SKU       string        `json:"sku,omitempty"`
	Started   time.Time     `json:"started"`
	Elapsed   time.Duration `json:"elapsed_ns"`
	Want      string        `json:"want"`
	OrderNo   string        `json:"order_no,omitempty"`
	PaymentNo string        `json:"payment_no,omitempty"`
	Attempts  []attempt     `json:"attempts,omitempty"`
	Error     string        `json:"error,omitempty"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		log.Print(err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: load run | summary | verify (use -h for flags)")
	}
	switch args[0] {
	case "run":
		return runLoad(ctx, args[1:])
	case "summary":
		fs := flag.NewFlagSet("summary", flag.ContinueOnError)
		file := fs.String("journal", "", "path to JSONL journal")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		rows, err := readJournal(*file)
		if err != nil {
			return err
		}
		return summarize(os.Stdout, rows)
	case "verify":
		return verify(ctx, args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runLoad(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	base := fs.String("url", "http://127.0.0.1:8080", "lab API base URL")
	runID := fs.String("run-id", "", "unique run ID, 4–32 lowercase letters, digits and hyphens")
	file := fs.String("journal", "", "new JSONL journal path")
	phaseFile := fs.String("phase-file", "", "optional file containing the current phase name")
	sku := fs.String("sku", "", "fixture SKU (comma-separated list for multi-SKU round-robin)")
	tenant := fs.String("tenant", "", "fixture tenant code")
	email := fs.String("email", "load@example.test", "fixture user email")
	rate := fs.Int("rate", 2, "scheduled trades per second (1–500)")
	duration := fs.Duration("duration", 2*time.Minute, "scheduling duration (1s–1h)")
	inflight := fs.Int("inflight", 8, "max concurrent trades (1–200)")
	cancelEvery := fs.Int("cancel-every", 5, "cancel every Nth order before payment; 0 disables cancels")
	if err := fs.Parse(args); err != nil {
		return err
	}
	skus, skuErr := parseSKUs(*sku)
	if fs.NArg() != 0 || !runPattern.MatchString(*runID) || *file == "" || *tenant == "" || skuErr != nil ||
		*rate < 1 || *rate > 500 || *duration < time.Second || *duration > time.Hour ||
		*inflight < 1 || *inflight > 200 || *cancelEvery < 0 {
		return errors.New("invalid run flags (run -h for usage)")
	}
	u, err := url.Parse(*base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid base URL")
	}
	password, mockSecret := os.Getenv("LOAD_PASSWORD"), os.Getenv("RT_PAYMENT_MOCK_SECRET")
	if password == "" || len(mockSecret) < 32 {
		return errors.New("set LOAD_PASSWORD and the lab RT_PAYMENT_MOCK_SECRET")
	}

	poolSize := max(*inflight, 32)
	transport := &http.Transport{
		MaxIdleConns:        poolSize,
		MaxIdleConnsPerHost: poolSize,
		IdleConnTimeout:     60 * time.Second,
	}
	c := client{
		base: strings.TrimRight(*base, "/"), sku: skus[0], mockSecret: mockSecret,
		http: &http.Client{
			Timeout:       4 * time.Second,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	defer c.http.CloseIdleConnections()
	if err := c.login(ctx, *tenant, *email, password); err != nil {
		return err
	}
	out, err := os.OpenFile(*file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()

	slots := make(chan struct{}, *inflight)
	var wg sync.WaitGroup
	var mu sync.Mutex
	enc := json.NewEncoder(out)
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var writeErr error
	var failed int
	record := func(t trade) {
		mu.Lock()
		defer mu.Unlock()
		if t.Error != "" {
			failed++
		}
		if writeErr == nil {
			writeErr = enc.Encode(t)
			if writeErr != nil {
				cancel()
			}
		}
	}
	log.Printf("load started: %s", *runID)

	interval := time.Second / time.Duration(*rate)
	start := time.Now()
	end := start.Add(*duration)
	var scheduleErr error
schedule:
	for index, at := 1, start; at.Before(end); index, at = index+1, at.Add(interval) {
		timer := time.NewTimer(time.Until(at))
		select {
		case <-writeCtx.Done():
			timer.Stop()
			break schedule
		case <-timer.C:
		}
		if !time.Now().Before(end) {
			break
		}
		phase := "steady"
		if *phaseFile != "" {
			data, err := os.ReadFile(*phaseFile)
			if err != nil {
				scheduleErr = fmt.Errorf("read phase: %w", err)
				break
			}
			phase = strings.TrimSpace(string(data))
			if phase == "" || len(phase) > 64 {
				scheduleErr = errors.New("phase name must contain 1–64 bytes")
				break
			}
		}
		tr := trade{
			Key:     fmt.Sprintf("%s-%06d", *runID, index),
			Phase:   phase,
			SKU:     skus[(index-1)%len(skus)],
			Started: time.Now().UTC(),
			Want:    "PAID",
		}
		if *cancelEvery > 0 && index%*cancelEvery == 0 {
			tr.Want = "CANCELLED"
		}
		select {
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				err := c.execute(writeCtx, &tr)
				tr.Elapsed = time.Since(tr.Started)
				if err != nil {
					tr.Error = err.Error()
				}
				record(tr)
			})
		default:
			tr.Error = "max concurrent trades reached"
			record(tr)
		}
	}
	wg.Wait()
	if err := errors.Join(writeErr, scheduleErr, ctx.Err(), out.Sync()); err != nil {
		return err
	}
	if failed != 0 {
		return fmt.Errorf("%d trades failed; inspect %s", failed, *file)
	}
	return nil
}

func readJournal(path string) ([]trade, error) {
	in, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	dec := json.NewDecoder(in)
	var rows []trade
	seen := make(map[string]bool)
	for {
		var tr trade
		if err := dec.Decode(&tr); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if tr.Key == "" || tr.Phase == "" || seen[tr.Key] {
			return nil, fmt.Errorf("invalid or duplicate journal trade %q", tr.Key)
		}
		seen[tr.Key] = true
		rows = append(rows, tr)
	}
	if len(rows) == 0 {
		return nil, errors.New("journal is empty")
	}
	return rows, nil
}

type statistics struct {
	Total      int     `json:"total"`
	Successful int     `json:"successful"`
	SuccessPct float64 `json:"success_pct"`
	P50MS      float64 `json:"p50_ms"`
	P95MS      float64 `json:"p95_ms"`
	P99MS      float64 `json:"p99_ms"`
	MaxMS      float64 `json:"max_ms"`
	samples    []time.Duration
}

func (s *statistics) add(success bool, elapsed time.Duration) {
	s.Total++
	if success {
		s.Successful++
	}
	s.samples = append(s.samples, elapsed)
}

func (s *statistics) finish() {
	if s.Total > 0 {
		s.SuccessPct = 100 * float64(s.Successful) / float64(s.Total)
		sort.Slice(s.samples, func(i, j int) bool { return s.samples[i] < s.samples[j] })
		pct := func(p int) float64 {
			idx := (p*s.Total+99)/100 - 1
			if idx < 0 {
				idx = 0
			}
			return float64(s.samples[idx]) / float64(time.Millisecond)
		}
		s.P50MS = pct(50)
		s.P95MS = pct(95)
		s.P99MS = pct(99)
		s.MaxMS = float64(s.samples[s.Total-1]) / float64(time.Millisecond)
	}
}

type phaseMetrics struct {
	OrdersCreated int            `json:"orders_acknowledged"`
	Paid          int            `json:"paid"`
	Cancelled     int            `json:"cancelled"`
	DurationSec   float64        `json:"duration_sec"`
	AchievedTPS   float64        `json:"achieved_tps"`
	HTTPStatuses  map[string]int `json:"http_statuses,omitempty"`
	Trades        statistics     `json:"trades"`
	HTTP          statistics     `json:"http_attempts"`
	First         statistics     `json:"first_http_attempts"`
	firstStart    time.Time
	lastEnd       time.Time
}

func (m *phaseMetrics) observeWindow(started time.Time, elapsed time.Duration) {
	if started.IsZero() {
		return
	}
	end := started.Add(elapsed)
	if m.firstStart.IsZero() || started.Before(m.firstStart) {
		m.firstStart = started
	}
	if m.lastEnd.IsZero() || end.After(m.lastEnd) {
		m.lastEnd = end
	}
}

func parseSKUs(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s == "" {
			return nil, errors.New("empty sku")
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, errors.New("sku required")
	}
	return out, nil
}

func summarize(out io.Writer, rows []trade) error {
	overall := &phaseMetrics{HTTPStatuses: map[string]int{}}
	phases := make(map[string]*phaseMetrics)
	for _, tr := range rows {
		if phases[tr.Phase] == nil {
			phases[tr.Phase] = &phaseMetrics{HTTPStatuses: map[string]int{}}
		}
		for _, m := range []*phaseMetrics{overall, phases[tr.Phase]} {
			m.observeWindow(tr.Started, tr.Elapsed)
			if tr.OrderNo != "" {
				m.OrdersCreated++
			}
			success := tr.Error == ""
			m.Trades.add(success, tr.Elapsed)
			if success && tr.Want == "PAID" {
				m.Paid++
			} else if success && tr.Want == "CANCELLED" {
				m.Cancelled++
			}
			seen := make(map[string]bool)
			for _, a := range tr.Attempts {
				ok := a.Status >= 200 && a.Status < 300
				m.HTTPStatuses[fmt.Sprintf("%d", a.Status)]++
				m.HTTP.add(ok, a.Elapsed)
				if !seen[a.Operation] {
					m.First.add(ok, a.Elapsed)
					seen[a.Operation] = true
				}
			}
		}
	}
	finish := func(m *phaseMetrics) {
		m.Trades.finish()
		m.HTTP.finish()
		m.First.finish()
		if !m.firstStart.IsZero() && m.lastEnd.After(m.firstStart) {
			m.DurationSec = m.lastEnd.Sub(m.firstStart).Seconds()
			if m.DurationSec > 0 {
				m.AchievedTPS = float64(m.Trades.Successful) / m.DurationSec
			}
		}
	}
	finish(overall)
	for _, m := range phases {
		finish(m)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"overall": overall, "phases": phases})
}
