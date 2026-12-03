package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ClaudeCode drives Claude Code headless through `claude -p` (spec/12): prompt
// in, stream-json events out, `--resume <session_id>` for the blocked→working
// edge.
type ClaudeCode struct {
	// Binary is the CLI path; default "claude", overridable via the ENV var
	// COVEY_CLAUDE_BIN (that is how we test the adapter against a fake binary).
	Binary string
	// CredentialHint rewrites a credential failure into the terms of the ENGINE
	// that uses this harness. Nil = Anthropic's own wording below, which is what
	// claude-code needs. An engine that drives the same binary against another
	// endpoint sets its own (educa-ai, spec/23): telling somebody to run
	// `claude setup-token` is wrong advice when the token comes from a gateway,
	// and wrong advice costs more time than none. Returning "" leaves the raw
	// text standing.
	CredentialHint func(raw string) string
}

// The CLI this adapter runs, and the variable that names another path for it.
// One place, read by the constructor below and declared in the descriptor, so
// that whoever asks the registry "what does this engine need in the sandbox?"
// gets the same answer the run uses.
const (
	claudeDefaultBinary = "claude"
	claudeBinEnv        = "COVEY_CLAUDE_BIN"
)

func NewClaudeCode() *ClaudeCode {
	bin := os.Getenv(claudeBinEnv)
	if bin == "" {
		bin = claudeDefaultBinary
	}
	return &ClaudeCode{Binary: bin}
}

func init() {
	RegisterRuntime(RuntimeDescriptor{
		Name:        "claude-code",
		Label:       "Claude Code",
		Description: "Real Claude Code sandbox (claude -p, headless). Needs an Anthropic credential under Secrets.",
		Credentials: []RuntimeCredential{
			// API key before subscription token: whoever has both should use
			// the one they are billed for on purpose, not by accident.
			{Kind: CredAPIKey, Label: "API key",
				Secret: "anthropic_api_key", EnvVar: "ANTHROPIC_API_KEY"},
			{Kind: CredSubscription, Label: "Subscription",
				Secret: "claude_code_oauth_token", EnvVar: "CLAUDE_CODE_OAUTH_TOKEN"},
		},
		CLI: RuntimeCLI{Name: claudeDefaultBinary, Env: claudeBinEnv},
		Capabilities: RuntimeCapabilities{Resume: true, SkillsDir: ".claude/skills",
			// The levels of `--effort`, in the binary's own spelling and order.
			// They are declared here rather than in the HTTP layer so that an
			// agent on another engine is not offered a control its engine does
			// not have (spec/12).
			EffortLevels: []string{"low", "medium", "high", "xhigh", "max"}},
		New: func() Runtime { return NewClaudeCode() },
		Setup: []SetupStep{
			{
				Text: "Obtain a credential — one of the two variants:",
				Items: []string{
					"Subscription (Pro/Max): run `claude setup-token` in a terminal → token with the prefix `sk-ant-oat…`. Uses your subscription quota, no separate billing.",
					"API (pay-per-token): API key `sk-ant-api…` from the Anthropic console. Billed separately.",
				},
			},
			{
				Text: "Store it under `Secrets` — key depending on the variant:",
				Items: []string{
					"Subscription token → key `claude_code_oauth_token`",
					"API key → key `anthropic_api_key`",
				},
			},
			{Text: "Set this agent's runtime to `claude-code`."},
			{Text: "Put a task into the backlog or `Wake` the agent — the control plane brokers the credential into the sandbox at runtime, short-lived."},
		},
	})
}

func (c *ClaudeCode) Name() string { return "claude-code" }

// streamEvent is the generic view of a stream-json line.
type streamEvent struct {
	Type         string   `json:"type"`
	Subtype      string   `json:"subtype"`
	SessionID    string   `json:"session_id"`
	Result       string   `json:"result"`
	IsError      bool     `json:"is_error"`
	Errors       []string `json:"errors"`
	NumTurns     int      `json:"num_turns"`
	TotalCostUSD float64  `json:"total_cost_usd"`
	// TerminalReason names why the run ended ("completed", "max_turns",
	// "api_error", …). For the turn limit it is the more reliable source than
	// subtype, because there only error_max_turns arrives.
	TerminalReason string `json:"terminal_reason"`
	// Usage: input_tokens counts ONLY the uncached input. With Claude Code
	// practically the entire context comes out of the prompt cache, so that
	// field stays in the low three digits while the run reads millions of
	// tokens. Without the two cache fields the input side of the billing is
	// off by three orders of magnitude — measured on a single run: 56
	// input_tokens against 2,341,568 cache_read_input_tokens.
	Usage struct {
		InputTokens         int64 `json:"input_tokens"`
		OutputTokens        int64 `json:"output_tokens"`
		CacheReadTokens     int64 `json:"cache_read_input_tokens"`
		CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
	// Message carries the model on the assistant events. The result event does
	// NOT name it, which is why cost entries used to end up with an empty model
	// and the cost breakdown reported everything as "unknown".
	Message struct {
		Model string `json:"model"`
	} `json:"message"`
	// SinceLast is model_usage_since_last_result: what this result line itself
	// spent, per model, since the session's previous result line. Kept raw and
	// decoded separately (sinceLast) so that an unexpected shape costs only this
	// field, never the whole result line.
	SinceLast json.RawMessage `json:"model_usage_since_last_result"`
}

// ccModelUsage is one model's entry in model_usage_since_last_result. Unknown
// fields are ignored. The thinking tokens are already part of OutputTokens.
type ccModelUsage struct {
	CostUSD                  float64 `json:"costUSD"`
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CacheReadInputTokens     int64   `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64   `json:"cacheCreationInputTokens"`
}

// sinceLast decodes model_usage_since_last_result; nil when the line has no
// such field (an older CLI) or it cannot be read — the caller then falls back
// to total_cost_usd.
func (ev streamEvent) sinceLast() map[string]ccModelUsage {
	if len(ev.SinceLast) == 0 {
		return nil
	}
	var m map[string]ccModelUsage
	if json.Unmarshal(ev.SinceLast, &m) != nil {
		return nil
	}
	return m
}

// outcome is the raw result of a single `claude` process, before it is mapped
// onto a RunResult. The cost and token fields are this process's own spend,
// summed over all of its result lines (see addResult).
type outcome struct {
	sessionID           string
	resultText          string
	subtype             string
	terminal            string
	model               string
	numTurns            int
	isError             bool
	errors              []string
	costUSD             float64
	inputTokens         int64
	outputTokens        int64
	cacheReadTokens     int64
	cacheCreationTokens int64
	sawResult           bool
	waitErr             error
	// lastTotalUSD is the session's running total_cost_usd as of the last
	// result line seen (haveTotal), the baseline for the fallback in addResult.
	lastTotalUSD float64
	haveTotal    bool
}

// addResult books one result line's own share of the spend.
//
// total_cost_usd is the SESSION's running total and grows across --resume.
// Booked as it stands, every resumed invocation (a continuation, a blocked
// task woken again, the handover after the turn limit) pays again for all
// invocations before it.
//
// With model_usage_since_last_result the line names its own share per model,
// money and tokens alike; those are summed.
//
// Without it (an older CLI) the money is total_cost_usd minus the session's
// total before this line: the previous line of this process, or the baseline
// the caller passed to stream. Where neither is known (the first line of a
// resumed process whose earlier total nobody kept) the total is booked as it
// stands — that may overcount, but nothing better is available. A total below
// the baseline does not carry the session's history and is booked as-is. The
// tokens are then the line's usage, which is per invocation already.
func (o *outcome) addResult(ev streamEvent) {
	if since := ev.sinceLast(); since != nil {
		for _, m := range since {
			o.costUSD += m.CostUSD
			o.inputTokens += m.InputTokens
			o.outputTokens += m.OutputTokens
			o.cacheReadTokens += m.CacheReadInputTokens
			o.cacheCreationTokens += m.CacheCreationInputTokens
		}
	} else {
		if o.haveTotal && ev.TotalCostUSD >= o.lastTotalUSD {
			o.costUSD += ev.TotalCostUSD - o.lastTotalUSD
		} else {
			o.costUSD += ev.TotalCostUSD
		}
		o.inputTokens += ev.Usage.InputTokens
		o.outputTokens += ev.Usage.OutputTokens
		o.cacheReadTokens += ev.Usage.CacheReadTokens
		o.cacheCreationTokens += ev.Usage.CacheCreationTokens
	}
	o.lastTotalUSD, o.haveTotal = ev.TotalCostUSD, true
}

// truncated recognizes the run that ended at the turn limit: Claude Code then
// reports subtype=error_max_turns or terminal_reason=max_turns — and, unlike
// with any other error, **no** result field. Without special handling such a
// run lands in the backlog as "failed", with no error text and no interim state.
func (o outcome) truncated() bool {
	return o.subtype == "error_max_turns" || o.terminal == "max_turns"
}

// maxTurnsSummaryPrompt fetches the interim state from the aborted session.
// Deliberately terse and without tools: one turn against the already cached
// context, and cheap compared to the run that would otherwise be lost — but not
// free. Measured on a real handover: 0.63 USD for that single turn, because
// --resume rewrites the cache (58,843 cache-creation tokens). That is the price
// of the follow-up task, and it belongs in the billing, hence res is updated in
// summarize().
const maxTurnsSummaryPrompt = `Your run was cut off at the turn limit — you are NOT finished.
Do not continue working now and do not call any tools. Answer only with a short
handover state (max. 15 lines, Markdown) in exactly this structure:

## Done
## Open
## Next step

Write it so that a colleague without your context can carry on from it: concrete
names (issue, MR, branch, file, path), no hints.`

// maxTurnsSummaryTimeout caps the summary run. It is a single turn without
// tools; if it takes longer, something is broken and the task should rather
// fail without a handover than occupy the sandbox.
const maxTurnsSummaryTimeout = 2 * time.Minute

func (c *ClaudeCode) buildArgs(spec RunSpec) ([]string, string) {
	prompt := spec.Title + "\n\n" + spec.Body
	if spec.ResumeSessionID != "" {
		// Resumption: Claude Code restores the context itself, we only feed in
		// the correlated event as the new input.
		prompt = spec.ResumeInput
		if prompt == "" {
			prompt = "The event you were waiting for has occurred. Continue the task."
		}
	}
	args := []string{"-p", prompt, "--output-format", "stream-json", "--verbose",
		"--dangerously-skip-permissions"}
	if spec.ResumeSessionID != "" {
		args = append(args, "--resume", spec.ResumeSessionID)
	}
	systemPrompt := spec.SystemPrompt
	if spec.MemoryContext != "" {
		systemPrompt += "\n\n" + spec.MemoryContext
	}
	if systemPrompt != "" {
		args = append(args, "--append-system-prompt", systemPrompt)
	}
	// The action proxy as an MCP server. Its tools have to stand in the SAME
	// --allowedTools list: the flag is a whitelist, it may appear only once, and
	// without the entry the run would ask for permission on every action — which
	// nobody answers in headless mode.
	allowed := spec.AllowedTools
	if spec.MCPConfig != "" {
		args = append(args, "--mcp-config", spec.MCPConfig)
		allowed = append(append([]string{}, allowed...), "mcp__covey")
	}
	if len(allowed) > 0 {
		args = append(args, "--allowedTools", strings.Join(allowed, ","))
	}
	// --tools next to --allowedTools, and the two are not the same thing:
	// --allowedTools decides what the run MAY use, --tools what EXISTS at all.
	// Only the latter keeps a tool's schema out of the prompt — and the prompt
	// is read afresh on every turn, so it is the schemas, not the calls, that
	// carry the cost. Without this flag a run drags the runtime's whole built-in
	// set along (Cron*, Workflow, ScheduleWakeup, RemoteTrigger, Task*, … — none
	// of which a covey agent ever touches).
	//
	// MCP tools stay out of it: --tools knows only built-in names, and the
	// action proxy reaches the run through --allowedTools.
	if builtin := BuiltinTools(spec.AllowedTools, spec.Skills); len(builtin) > 0 {
		args = append(args, "--tools", strings.Join(builtin, ","))
	}
	if spec.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(spec.MaxTurns))
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	return args, prompt
}

// runDir is the working directory of the `claude` process: WorkDir, or the home
// without one.
//
// With one exception. Claude Code keeps a session's transcript per working
// directory, and `--resume <id>` looks only in the directory of the cwd it is
// started in. A task that went blocked while runs still started in the home
// (before #271) has its session there; resuming it from its scratch directory
// would find nothing and lose the thread. Such a resume starts where its session
// lies.
func runDir(spec RunSpec) string {
	if spec.WorkDir == "" {
		return spec.HomeDir
	}
	if spec.ResumeSessionID != "" &&
		!hasSession(spec.HomeDir, spec.WorkDir, spec.ResumeSessionID) &&
		hasSession(spec.HomeDir, spec.HomeDir, spec.ResumeSessionID) {
		return spec.HomeDir
	}
	return spec.WorkDir
}

// hasSession reports whether Claude Code holds the transcript of session id for
// runs started in cwd: ~/.claude/projects/<cwd>/<id>.jsonl, where <cwd> is the
// path with every character that is not an ASCII letter or digit replaced by
// "-". Both the path as given and its resolved form are tried, because the
// process sees the resolved one (macOS: /var is /private/var).
func hasSession(home, cwd, id string) bool {
	if home == "" || cwd == "" || id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return false
	}
	candidates := []string{cwd}
	if real, err := filepath.EvalSymlinks(cwd); err == nil && real != cwd {
		candidates = append(candidates, real)
	}
	for _, c := range candidates {
		path := filepath.Join(home, ".claude", "projects", claudeProjectKey(c), id+".jsonl")
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

// claudeProjectKey replaces per character, not per byte: Claude Code does it on
// a JavaScript string, where "ü" is one character and becomes one "-".
func claudeProjectKey(cwd string) string {
	var b strings.Builder
	for _, ch := range cwd {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' {
			b.WriteRune(ch)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// stream starts a `claude` process, passes every stream-json line 1:1 into the
// recording and collects the raw result from it. baseline, when not nil, is the
// session's total_cost_usd before this process (see addResult).
func (c *ClaudeCode) stream(ctx context.Context, spec RunSpec, args []string, baseline *float64, onEvent func(kind string, payload json.RawMessage)) (outcome, error) {
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	// Working directory and home are separate: Claude Code looks for CLAUDE.md,
	// .claude/agents, skills and commands relative to the cwd — that way a
	// sub-run in the project checkout gets its harness while keeping the agent
	// home.
	cmd.Dir = runDir(spec)
	// Environment without the daemon's COVEY_* variables (see childEnv): the run
	// gets only what the caller explicitly hands it — otherwise a hook or MCP
	// server from the project would inherit the daemon token.
	cmd.Env = childEnv(spec.Env...)
	cmd.Env = append(cmd.Env, "HOME="+spec.HomeDir)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return outcome{}, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return outcome{}, fmt.Errorf("starting claude: %w", err)
	}

	var out outcome
	if baseline != nil {
		out.lastTotalUSD, out.haveTotal = *baseline, true
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		// Every stream-json line goes out 1:1 as a recording event.
		raw := json.RawMessage(append([]byte(nil), line...))
		onEvent("runtime", raw)

		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue // tolerate non-JSON lines, the recording has them anyway
		}
		if ev.SessionID != "" {
			out.sessionID = ev.SessionID
		}
		// The model is only named on the way past (system/init and every
		// assistant event), never on the result. Whoever wants it has to pick it
		// up here.
		if ev.Message.Model != "" {
			out.model = ev.Message.Model
		}
		if ev.Type == "result" {
			out.sawResult = true
			out.resultText = ev.Result
			out.subtype = ev.Subtype
			out.terminal = ev.TerminalReason
			out.numTurns = ev.NumTurns
			out.isError = ev.IsError
			out.errors = ev.Errors
			out.addResult(ev)
		}
	}
	out.waitErr = cmd.Wait()
	if scanErr := scanner.Err(); scanErr != nil && out.waitErr == nil {
		out.waitErr = scanErr
	}
	return out, nil
}

func (c *ClaudeCode) Run(ctx context.Context, spec RunSpec, onEvent func(kind string, payload json.RawMessage)) (RunResult, error) {
	args, _ := c.buildArgs(spec)
	// No baseline: a fresh session starts at 0 anyway, and for a resumed one
	// the earlier total is not known here.
	out, err := c.stream(ctx, spec, args, nil, onEvent)
	if err != nil {
		return RunResult{}, err
	}

	res := RunResult{
		SessionID:           out.sessionID,
		CostUSD:             out.costUSD,
		InputTokens:         out.inputTokens,
		OutputTokens:        out.outputTokens,
		CacheReadTokens:     out.cacheReadTokens,
		CacheCreationTokens: out.cacheCreationTokens,
		Model:               out.model,
	}
	resultText := out.resultText
	if out.isError {
		res.Status = "failed"
		// Not every error subtype fills result — then errors[] carries the text.
		res.Error = out.resultText
		if res.Error == "" {
			res.Error = strings.Join(out.errors, "; ")
		}
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	// Turn limit: no result, but a half-finished run. Instead of letting it fail
	// silently we fetch the handover state from the session and report it as
	// "incomplete" — the control plane turns that into a follow-up task that
	// carries on exactly here (spec/03).
	if out.truncated() {
		res.Status = "incomplete"
		res.Error = fmt.Sprintf("turn limit reached (%d turns) — run cut off before it produced a result", out.numTurns)
		res.Result = c.summarize(ctx, spec, out, onEvent, &res)
		return res, nil
	}
	if out.waitErr != nil && !out.sawResult {
		// Exit ≠ 0 without a result event: the hard failure path (spec/12).
		res.Status = "failed"
		res.Error = fmt.Sprintf("claude exit: %v", out.waitErr)
		return res, nil
	}
	if res.Status == "failed" {
		if c.CredentialHint != nil {
			// The engine on top of this harness words its own credential
			// failures; the Anthropic-specific rewrites below do not apply to it.
			if hint := c.CredentialHint(res.Error); hint != "" {
				res.Error = hint
			}
			return res, nil
		}
		// "Not logged in · Please run /login" means: no credential arrived in the
		// sandbox. Untranslated this reads like a covey login problem — hence the
		// actionable hint here.
		if strings.Contains(res.Error, "/login") {
			res.Error = fmt.Sprintf(
				"Claude Code has no credential in the sandbox (%q). "+
					"Store `anthropic_api_key` (API key) or `claude_code_oauth_token` "+
					"(subscription, via `claude setup-token`) in covey under Secrets.",
				res.Error)
		}
		// "Invalid bearer token" (401): the brokered subscription token has
		// expired or been revoked — untranslated that sounds like a covey bug.
		if strings.Contains(res.Error, "Invalid bearer token") ||
			strings.Contains(res.Error, "OAuth token has expired") {
			res.Error = fmt.Sprintf(
				"The stored subscription token is rejected by the Anthropic API (%q). "+
					"Subscription tokens expire and are revoked on a new login — run "+
					"`claude setup-token` in a terminal and save the new token in covey under "+
					"Secrets as `claude_code_oauth_token`.",
				res.Error)
		}
		return res, nil
	}
	applyStatus(&res, resultText)
	return res, nil
}

// summarize asks the session cut off at the turn limit for its handover state:
// a single turn via --resume on the already cached context, without tools. The
// result becomes the task's interim state and the brief of its follow-up task.
//
// Best-effort: if the extra run fails (no session ID, timeout, error), the main
// run's error text stands — the follow-up task is then created without a
// handover, but it is created. The cost of the extra run is added to the result
// so that billing stays complete — its OWN cost only: it resumes the same
// session, whose running total already contains the main run. The main run's
// last total is handed on as the baseline for a CLI without per-line usage.
func (c *ClaudeCode) summarize(ctx context.Context, spec RunSpec, main outcome, onEvent func(kind string, payload json.RawMessage), res *RunResult) string {
	sessionID := main.sessionID
	if sessionID == "" {
		return ""
	}
	args := []string{"-p", maxTurnsSummaryPrompt, "--output-format", "stream-json", "--verbose",
		"--dangerously-skip-permissions", "--resume", sessionID, "--max-turns", "1"}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	sctx, cancel := context.WithTimeout(ctx, maxTurnsSummaryTimeout)
	defer cancel()

	var baseline *float64
	if main.haveTotal {
		baseline = &main.lastTotalUSD
	}
	out, err := c.stream(sctx, spec, args, baseline, onEvent)
	res.CostUSD += out.costUSD
	res.InputTokens += out.inputTokens
	res.OutputTokens += out.outputTokens
	res.CacheReadTokens += out.cacheReadTokens
	res.CacheCreationTokens += out.cacheCreationTokens
	if res.Model == "" {
		res.Model = out.model
	}
	if err != nil || out.isError {
		return ""
	}
	return strings.TrimSpace(out.resultText)
}
