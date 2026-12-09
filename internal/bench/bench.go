// Package bench measures a local harness over MCP Streamable HTTP.
package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

type options struct {
	endpoint     *url.URL
	tokenFile    string
	profile      string
	agyWorkspace string
	fixtureDir   string
	iterations   int
	concurrency  int
	timeout      time.Duration
	shell        bool
	jobs         bool
	pollAttempts int
	pollInterval time.Duration
	pid          int
}

func parseOptions(args []string, help io.Writer) (options, error) {
	var cfg options
	var endpoint string
	flags := flag.NewFlagSet("gemini-harness bench", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&endpoint, "url", "", "required local MCP URL, for example http://127.0.0.1:8765/mcp")
	flags.StringVar(&cfg.tokenFile, "token-file", "", "private regular file containing only the bearer token (alternative to GEMINI_HARNESS_BENCH_TOKEN)")
	flags.StringVar(&cfg.profile, "profile", "auto", "tool profile: auto, direct, compact, or agy")
	flags.StringVar(&cfg.agyWorkspace, "agy-workspace", "", "absolute server-side fixture directory for the agy read alias")
	flags.StringVar(&cfg.fixtureDir, "fixture-dir", "", "optional local workspace directory for temporary .bench_fixture/ files (auto-created and cleaned up on exit)")
	flags.IntVar(&cfg.iterations, "iterations", 10, "samples per operation per concurrency level")
	flags.IntVar(&cfg.concurrency, "concurrency", 4, "worker count for the concurrent pass (1 runs only sequential)")
	flags.DurationVar(&cfg.timeout, "timeout", 5*time.Second, "timeout per HTTP request including response parsing")
	flags.BoolVar(&cfg.shell, "shell", false, "include a fixed short command on a harness configured for sandboxed execution")
	flags.BoolVar(&cfg.jobs, "jobs", false, "include a fixed short detached job and poll for completion")
	flags.IntVar(&cfg.pollAttempts, "poll-attempts", 40, "maximum job status requests per sample")
	flags.DurationVar(&cfg.pollInterval, "poll-interval", 25*time.Millisecond, "delay between job status requests")
	flags.IntVar(&cfg.pid, "pid", 0, "local server PID for before/after Linux /proc snapshots")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(help)
			fmt.Fprintln(help, "Usage: gemini-harness bench -url http://127.0.0.1:8765/mcp [options]")
			flags.PrintDefaults()
			return cfg, flag.ErrHelp
		}
		return cfg, BenchmarkError("invalid arguments (use -help)")
	}
	if flags.NArg() != 0 || cfg.iterations < 1 || cfg.iterations > 10000 || cfg.concurrency < 1 || cfg.concurrency > 256 ||
		cfg.timeout <= 0 || cfg.pollAttempts < 1 || cfg.pollAttempts > 1000 || cfg.pollInterval <= 0 || cfg.pid < 0 {
		return cfg, BenchmarkError("invalid arguments (use -help)")
	}
	cfg.endpoint = ValidateLocalEndpoint(endpoint)
	if cfg.endpoint == nil {
		return cfg, BenchmarkError("-url must be an explicit local HTTP(S) MCP URL without credentials, query, or fragment")
	}
	switch cfg.profile {
	case "auto", "direct", "compact":
	case "agy":
		if !path.IsAbs(cfg.agyWorkspace) || strings.ContainsAny(cfg.agyWorkspace, "\r\n\x00") {
			return cfg, BenchmarkError("-profile agy requires an absolute -agy-workspace")
		}
	default:
		return cfg, BenchmarkError("unknown tool profile")
	}
	if strings.ContainsAny(cfg.fixtureDir, "\r\n\x00") {
		return cfg, BenchmarkError("invalid -fixture-dir")
	}
	return cfg, nil
}

// ValidateLocalEndpoint validates address as a loopback HTTP(S) MCP endpoint without query or fragment.
// Returns nil if invalid.
func ValidateLocalEndpoint(address string) *url.URL {
	if err := netguard.ValidateLoopbackURL(address); err != nil {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.ForceQuery || strings.ContainsAny(address, "?#") {
		return nil
	}
	if u.Path == "" {
		u.Path = "/mcp"
	}
	return u
}

// LoadBearerToken loads and validates the benchmark bearer token from filename or GEMINI_HARNESS_BENCH_TOKEN.
func LoadBearerToken(filename string) (string, error) {
	token := os.Getenv("GEMINI_HARNESS_BENCH_TOKEN")
	if filename != "" {
		// Check before opening so an accidental FIFO cannot block the driver.
		info, err := os.Lstat(filename)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return "", BenchmarkError("token file must be a private regular file")
		}
		file, err := os.Open(filename)
		if err != nil {
			return "", BenchmarkError("could not open token file")
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0077 != 0 {
			return "", BenchmarkError("token file changed before reading")
		}
		data, err := io.ReadAll(io.LimitReader(file, 4097))
		if err != nil || len(data) > 4096 {
			return "", BenchmarkError("could not read token file")
		}
		token = string(data)
	}
	token = strings.TrimSpace(token)
	if filename != "" && token == "" {
		return "", BenchmarkError("token file is empty")
	}
	for _, char := range token {
		if char <= ' ' || char > '~' {
			return "", BenchmarkError("invalid bearer token")
		}
	}
	return token, nil
}

// Latency summarizes p50 and p95 latency in milliseconds.
type Latency struct {
	P50 *float64 `json:"p50_ms"`
	P95 *float64 `json:"p95_ms"`
}

func percentiles(times []time.Duration) Latency {
	if len(times) == 0 {
		return Latency{}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	p50 := milliseconds(times[(50*len(times)+99)/100-1])
	p95 := milliseconds(times[(95*len(times)+99)/100-1])
	return Latency{P50: &p50, P95: &p95}
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Row captures benchmark measurements for one operation and concurrency level.
type Row struct {
	Operation       string         `json:"operation"`
	Method          string         `json:"method"`
	Workers         int            `json:"workers"`
	Samples         int            `json:"samples"`
	Attempted       int            `json:"attempted_samples"`
	Unstarted       int            `json:"unstarted_samples"`
	Successes       int            `json:"successes"`
	Errors          map[string]int `json:"errors"`
	Latency         Latency        `json:"successful_sample_latency"`
	WallMS          float64        `json:"wall_ms"`
	Throughput      float64        `json:"successful_samples_per_sec"`
	Traffic         Traffic        `json:"http"`
	FixtureReads    int            `json:"fixture_reads_per_sample,omitempty"`
	Polls           int            `json:"poll_requests,omitempty"`
	PollSuccess     int            `json:"successful_polls,omitempty"`
	PollLatency     *Latency       `json:"successful_poll_latency,omitempty"`
	PendingJobIDs   []string       `json:"jobs_without_observed_terminal_status,omitempty"`
	UnknownLaunches int            `json:"unknown_job_launches,omitempty"`
}

func measure(ctx context.Context, op operation, n, workers int) Row {
	type sample struct {
		observation
		elapsed   time.Duration
		attempted bool
	}
	results := make([]sample, n)
	var next atomic.Int32
	var running sync.WaitGroup
	began := time.Now()
	for worker := 0; worker < workers && worker < n; worker++ {
		running.Add(1)
		go func() {
			defer running.Done()
			for {
				index := int(next.Add(1)) - 1
				if index >= n || ctx.Err() != nil {
					return
				}
				start := time.Now()
				result := op.run(ctx)
				results[index] = sample{result, time.Since(start), true}
			}
		}()
	}
	running.Wait()
	wall := time.Since(began)
	if workers > n {
		workers = n
	}
	result := Row{Operation: op.name, Method: op.method, Workers: workers, Samples: n, Errors: map[string]int{}, WallMS: milliseconds(wall), FixtureReads: op.fixtureReads}
	var successful, pollOK []time.Duration
	for _, sample := range results {
		if !sample.attempted {
			result.Unstarted++
			continue
		}
		result.Attempted++
		result.Traffic.add(sample.Traffic)
		result.Polls += sample.polls
		pollOK = append(pollOK, sample.pollOK...)
		if sample.pendingJobID != "" {
			result.PendingJobIDs = append(result.PendingJobIDs, sample.pendingJobID)
		}
		if sample.unknownLaunch {
			result.UnknownLaunches++
		}
		if sample.err != nil {
			result.Errors[sample.err.Error()]++
			continue
		}
		result.Successes++
		successful = append(successful, sample.elapsed)
	}
	result.Latency = percentiles(successful)
	if wall > 0 {
		result.Throughput = float64(result.Successes) / wall.Seconds()
	}
	if result.Polls > 0 {
		result.PollSuccess = len(pollOK)
		pollLatency := percentiles(pollOK)
		result.PollLatency = &pollLatency
	}
	return result
}

// ProcessSnapshot captures RSS, threads, and CPU ticks for a local server PID.
type ProcessSnapshot struct {
	RSSKiB    uint64 `json:"rss_kib"`
	Threads   uint64 `json:"threads"`
	UserTicks uint64 `json:"user_cpu_ticks"`
	SysTicks  uint64 `json:"system_cpu_ticks"`
	StartTick uint64 `json:"start_tick_since_boot"`
}

// ProcessReport pairs before/after process snapshots.
type ProcessReport struct {
	PID    int              `json:"pid"`
	Before *ProcessSnapshot `json:"before,omitempty"`
	After  *ProcessSnapshot `json:"after,omitempty"`
	Error  string           `json:"error,omitempty"`
}

func snapshot(pid int) (*ProcessSnapshot, error) {
	prefix := "/proc/" + strconv.Itoa(pid) + "/"
	stat, err := os.ReadFile(prefix + "stat")
	if err != nil {
		return nil, BenchmarkError("proc_stat_unavailable")
	}
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return nil, BenchmarkError("invalid_proc_stat")
	}
	values := strings.Fields(string(stat[end+1:]))
	if len(values) < 20 {
		return nil, BenchmarkError("invalid_proc_stat")
	}
	result := &ProcessSnapshot{}
	user, errUser := strconv.ParseUint(values[11], 10, 64)
	system, errSystem := strconv.ParseUint(values[12], 10, 64)
	start, errStart := strconv.ParseUint(values[19], 10, 64)
	if errUser != nil || errSystem != nil || errStart != nil {
		return nil, BenchmarkError("invalid_proc_stat")
	}
	result.UserTicks, result.SysTicks, result.StartTick = user, system, start
	status, err := os.ReadFile(prefix + "status")
	if err != nil {
		return nil, BenchmarkError("proc_status_unavailable")
	}
	var rssOK, threadsOK bool
	for _, line := range strings.Split(string(status), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 3 && parts[0] == "VmRSS:" && parts[2] == "kB" {
			result.RSSKiB, err = strconv.ParseUint(parts[1], 10, 64)
			rssOK = err == nil
		}
		if len(parts) == 2 && parts[0] == "Threads:" {
			result.Threads, err = strconv.ParseUint(parts[1], 10, 64)
			threadsOK = err == nil
		}
	}
	if !rssOK || !threadsOK {
		return nil, BenchmarkError("incomplete_proc_status")
	}
	return result, nil
}

// SchemaReport summarizes MCP tool discovery overhead.
type SchemaReport struct {
	Tools      int            `json:"tool_count"`
	HTTP       Traffic        `json:"discovery_http"`
	EstTokens  float64        `json:"estimated_json_rpc_tokens"`
	AliasBytes map[string]int `json:"agy_declaration_bytes,omitempty"`
}

// Report is the complete JSON output produced by Run.
type Report struct {
	Protocol    string            `json:"protocol_version,omitempty"`
	Profile     string            `json:"profile,omitempty"`
	Initialize  Traffic           `json:"initialize_http"`
	Schema      *SchemaReport     `json:"schema,omitempty"`
	StartupStep string            `json:"startup_step,omitempty"`
	StartupErr  string            `json:"startup_error,omitempty"`
	Skipped     map[string]string `json:"skipped,omitempty"`
	Rows        []Row             `json:"benchmarks"`
	Process     *ProcessReport    `json:"process,omitempty"`
	Method      string            `json:"method"`
	TokenMethod string            `json:"token_estimate_method"`
	Timeout     string            `json:"per_request_timeout"`
	MaxPolls    int               `json:"max_polls_per_job,omitempty"`
	PollDelay   string            `json:"poll_interval,omitempty"`
}

func benchmark(ctx context.Context, c *Client, cfg options) (r Report, failed bool) {
	r = Report{
		Rows:        []Row{},
		Method:      "Local HTTP with connection reuse, sequential then concurrent per operation. Latency uses nearest rank over successful samples. Throughput is successful samples divided by phase wall time. Response body bytes count bytes read, including partial reads and SSE buffering, excluding HTTP headers and HTTP framing. Bodies rejected before reading contribute zero bytes.",
		TokenMethod: "Discovery JSON-RPC response bytes divided by four, excluding SSE framing and notifications. Alias declarations, when advertised, are compact MCP JSON bytes. Model call accuracy is unmeasured.",
		Timeout:     cfg.timeout.String(),
	}
	if cfg.jobs {
		r.MaxPolls, r.PollDelay = cfg.pollAttempts, cfg.pollInterval.String()
	}
	if cfg.pid != 0 {
		proc := &ProcessReport{PID: cfg.pid}
		r.Process = proc
		var err error
		proc.Before, err = snapshot(cfg.pid)
		if err != nil {
			proc.Error, failed = err.Error(), true
		}
		defer func() {
			proc.After, err = snapshot(cfg.pid)
			if err != nil {
				proc.Error, failed = err.Error(), true
			} else if proc.Before != nil && proc.After.StartTick != proc.Before.StartTick {
				proc.Error, failed = "pid_changed_during_benchmark", true
			}
		}()
	}
	counts, err := c.Initialize(ctx)
	r.Initialize = counts
	if err != nil {
		r.StartupStep, r.StartupErr = "initialize", err.Error()
		return r, true
	}
	r.Protocol = c.version
	tools, counts, err := c.list(ctx, nil)
	if err != nil {
		r.StartupStep, r.StartupErr = "tools/list", err.Error()
		return r, true
	}
	r.Schema = &SchemaReport{Tools: len(tools), HTTP: counts, EstTokens: float64(counts.JSONBytes) / 4}
	for _, name := range []string{"read_file", "run_command"} {
		if tools.has(name) {
			var compact bytes.Buffer
			if json.Compact(&compact, tools[name].declaration) == nil {
				if r.Schema.AliasBytes == nil {
					r.Schema.AliasBytes = map[string]int{}
				}
				r.Schema.AliasBytes[name] = compact.Len()
			}
		}
	}
	profile, err := chooseProfile(tools, cfg.profile)
	if err != nil {
		r.StartupStep, r.StartupErr = "tool_profile", err.Error()
		return r, true
	}
	r.Profile = profile
	file1, file2, cleanup, err := prepareFixtures(ctx, c, cfg, tools, profile)
	defer cleanup()
	if err != nil {
		r.StartupStep, r.StartupErr = "fixtures", err.Error()
		return r, true
	}
	ops, skipped, err := workload(c, cfg, tools, profile, file1, file2)
	r.Skipped = skipped
	if err != nil {
		r.StartupStep, r.StartupErr, failed = "workload", err.Error(), true
	}
	for _, op := range ops {
		workers := []int{1}
		if cfg.concurrency > 1 && cfg.iterations > 1 {
			workers = append(workers, cfg.concurrency)
		}
		for _, n := range workers {
			result := measure(ctx, op, cfg.iterations, n)
			failed = failed || result.Successes != result.Samples
			r.Rows = append(r.Rows, result)
		}
	}
	return r, failed
}

// Run executes the benchmark CLI with the given arguments.
func Run(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	cfg, err := parseOptions(args, output)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	token, err := LoadBearerToken(cfg.tokenFile)
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	c := NewClient(cfg.endpoint, token, cfg.timeout, cfg.concurrency)
	defer c.CloseIdleConnections()
	r, failed := benchmark(ctx, c, cfg)
	enc := json.NewEncoder(output)
	enc.SetIndent("", "  ")
	if enc.Encode(r) != nil {
		fmt.Fprintln(diagnostics, "could not write benchmark report")
		return 1
	}
	if failed {
		return 1
	}
	return 0
}
