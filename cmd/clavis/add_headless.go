package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mutex-solutions/clavis/internal/claude"
	"github.com/mutex-solutions/clavis/internal/profile"
	"github.com/mutex-solutions/clavis/internal/provider"
	"github.com/mutex-solutions/clavis/internal/ui"
)

// Exit codes are stable across all commands so agents can branch on them.
const (
	exitUsage      = 2 // bad flags / missing required flag
	exitProvider   = 3 // unknown provider or bad base URL
	exitExists     = 4 // profile name already taken
	exitValidation = 5 // key/health check failed
	exitSave       = 6 // couldn't write the profile to disk
	exitNotFound   = 7 // named profile does not exist / not loadable
	exitNoClaude   = 8 // the claude binary isn't installed / on PATH
)

// addResult is the machine-readable result emitted with --json.
type addResult struct {
	OK      bool   `json:"ok"`
	Profile string `json:"profile,omitempty"`
	Path    string `json:"path,omitempty"`
	Error   string `json:"error,omitempty"`
	// Field names the caller must fix, when the failure is a bad/missing flag.
	Field string `json:"field,omitempty"`
}

// authModeFor maps a provider's auth kind onto the profile field. OAuth is a
// property of the provider entry; the profile stores it so a launch does not
// have to re-derive it from an id that a user may later rename.
func authModeFor(p provider.Provider) string {
	if p.OAuth {
		return profile.AuthOAuth
	}
	return ""
}

func runAddOrHeadless(args []string) {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	providerID := fs.String("provider", "", "Provider ID (deepseek, anthropic, zai, ...) — required")
	model := fs.String("model", "", "Primary model, the Opus tier and the session model — required unless --model-mode pick")
	modelMode := fs.String("model-mode", "", "Set to 'pick' to choose a model at every launch instead of binding one")
	sonnetModel := fs.String("sonnet-model", "", "Sonnet tier (falls back to --model)")
	reasoningModel := fs.String("reasoning-model", "", "Deprecated alias for --model")
	fastModel := fs.String("fast-model", "", "Fast/cheap model (falls back to --model)")
	subagentModel := fs.String("subagent-model", "", "Subagent model (falls back to --model)")
	fableModel := fs.String("fable-model", "", "Fable model (falls back to --model)")
	baseURL := fs.String("base-url", "", "Base URL (required only for --provider custom)")
	alias := fs.String("alias", "", "Profile name (auto-generated if empty)")
	key := fs.String("key", "", "API key (insecure on shared hosts — prefer --key-file/--key-env)")
	keyFile := fs.String("key-file", "", "Read the API key from this file")
	keyEnv := fs.String("key-env", "", "Read the API key from this environment variable")
	keyStdin := fs.Bool("key-stdin", false, "Read the API key from stdin")
	setupToken := fs.Bool("setup-token", false, "Run `claude setup-token` now and use the token it prints (Claude subscription)")
	overwrite := fs.Bool("overwrite", false, "Replace an existing profile of the same name (upsert)")
	contextWindow := fs.Int("context-window", 0, "The model's real context window in tokens (stops Claude Code assuming 200K)")
	compactWindow := fs.Int("compact-window", 0, "Token count at which auto-compaction fires (capped at --context-window)")
	compactPct := fs.Int("compact-pct", 0, "Auto-compact threshold, 1-100 (%)")
	maxTokens := fs.Int("max-tokens", 0, "Max output tokens per request")
	effort := fs.String("effort", "", "Effort level: low|medium|high|xhigh|max|auto")
	timeoutMs := fs.Int("timeout", 0, "API timeout in ms (default 600000)")
	noThinking := fs.Bool("no-thinking", false, "Disable thinking tokens")
	minimal := fs.Bool("bare", false, "Minimal mode (fewer env vars set)")
	isolated := fs.Bool("isolated", false, "Use an isolated CLAUDE_CONFIG_DIR (default: share your ~/.claude)")
	customHeaders := fs.String("headers", "", `Custom headers, "Key: val\nKey2: val2"`)
	asJSON := fs.Bool("json", false, "Emit a machine-readable JSON result (for agents)")
	fs.Usage = func() { printAddHelp(fs) }

	// -h/--help before parsing so it never looks like a parse error.
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "-help" {
			printAddHelp(fs)
			return
		}
	}

	// No flags at all → launch the interactive wizard (requires a terminal).
	if !hasAnyFlag(args) {
		requireTTY("clavis add --provider <id> --model <id> --key <k> --json")
		runAdd()
		return
	}

	if err := fs.Parse(args); err != nil {
		// fs already printed the error + usage to stderr.
		os.Exit(exitUsage)
	}

	fail := func(code int, field, msg string) {
		if *asJSON {
			out, _ := json.Marshal(addResult{OK: false, Error: msg, Field: field})
			fmt.Fprintln(os.Stderr, string(out))
		} else {
			fmt.Fprintln(os.Stderr, ui.Error(msg))
		}
		os.Exit(code)
	}

	if *providerID == "" {
		fail(exitUsage, "provider", "--provider is required")
	}
	prov, err := provider.Get(*providerID)
	if err != nil {
		fail(exitProvider, "provider", err.Error())
	}
	// --reasoning-model used to be the Opus tier; Opus is the primary now, so
	// it survives as an alias rather than silently setting a different field.
	if *reasoningModel != "" && *model == "" {
		*model = *reasoningModel
	}
	if *modelMode == "pick" {
		if *model != "" || *sonnetModel != "" || *fastModel != "" || *subagentModel != "" || *fableModel != "" {
			fail(exitUsage, "model-mode", "--model-mode pick cannot be combined with --model/--sonnet-model/--fast-model/--subagent-model/--fable-model")
		}
	} else if *modelMode != "" {
		fail(exitUsage, "model-mode", `--model-mode only accepts "pick"`)
	} else if *model == "" && !prov.OAuth {
		// A setup-token profile may leave the model to Claude itself.
		fail(exitUsage, "model", "--model is required (or pass --model-mode pick)")
	}

	if *setupToken && (*key != "" || *keyFile != "" || *keyEnv != "" || *keyStdin) {
		fail(exitUsage, "key", "--setup-token mints its own token; don't also pass a key")
	}

	// Resolve the key from exactly one source, in order of increasing safety.
	// --key-env and --key-stdin keep the secret out of argv (ps/history).
	apiKey := *key
	switch {
	case *setupToken:
		if !prov.OAuth {
			fail(exitUsage, "setup-token", "--setup-token requires a provider that uses a Claude setup token (claude)")
		}
		if !ui.StdoutIsTTY() {
			fail(exitUsage, "setup-token", "claude setup-token needs a terminal; run it yourself and pass the token with --key-stdin")
		}
		claudePath, err := claude.FindClaude()
		if err != nil {
			fail(exitNoClaude, "claude", err.Error())
		}
		if !*asJSON {
			fmt.Fprintln(os.Stderr, ui.DimStyle.Render("  Approve the login in your browser; the token is captured when it prints."))
		}
		tok, err := claude.RunSetupToken(claudePath)
		if err != nil {
			fail(exitValidation, "setup-token", fmt.Sprintf("%v — run `claude setup-token` and pass the token with --key-stdin", err))
		}
		apiKey = tok
	case *keyStdin:
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<16))
		if err != nil {
			fail(exitUsage, "key-stdin", fmt.Sprintf("cannot read key from stdin: %v", err))
		}
		apiKey = strings.TrimSpace(string(data))
	case *keyEnv != "":
		apiKey = strings.TrimSpace(os.Getenv(*keyEnv))
		if apiKey == "" {
			fail(exitUsage, "key-env", fmt.Sprintf("environment variable %q is empty or unset", *keyEnv))
		}
	case *keyFile != "":
		data, err := os.ReadFile(*keyFile)
		if err != nil {
			fail(exitUsage, "key-file", fmt.Sprintf("cannot read key file: %v", err))
		}
		apiKey = strings.TrimSpace(string(data))
	}
	if apiKey == "" {
		fail(exitUsage, "key", "an API key is required (--key, --key-file, --key-env, or --key-stdin)")
	}

	url := *baseURL
	if url == "" {
		url = prov.BaseURL
	}
	if url == "" {
		fail(exitProvider, "base-url", "--base-url is required for custom providers")
	}

	name := *alias
	if name == "" {
		name = profile.NextAlias(*providerID)
	}
	if err := profile.ValidName(name); err != nil {
		fail(exitUsage, "alias", err.Error())
	}
	var createdAt string
	if profile.Exists(name) {
		if !*overwrite {
			fail(exitExists, "alias", fmt.Sprintf("profile %q already exists (use --overwrite to replace)", name))
		}
		// Preserve the original creation time on an upsert.
		if existing, e := profile.Load(name); e == nil {
			createdAt = existing.CreatedAt
		}
	}

	is3P := prov.ID != "anthropic" && !prov.OAuth
	noTraffic := is3P
	noBetas := is3P
	noAttr := is3P

	if *modelMode == "pick" {
		if !*asJSON {
			fmt.Println(ui.DimStyle.Render("  Model is chosen at launch; nothing to validate yet."))
		}
	} else {
		if !*asJSON {
			fmt.Print(ui.DimStyle.Render("  Validating... "))
		}
		var err error
		if prov.OAuth {
			// An inference call would spend subscription quota and answers 429
			// when the account is merely busy, so validate with the listing.
			err = provider.CheckOAuth(url, apiKey)
		} else {
			err = provider.Ping(url, apiKey, *model)
		}
		if err != nil {
			fail(exitValidation, "key", fmt.Sprintf("key validation failed: %v", err))
		}
		if !*asJSON {
			fmt.Println(ui.Success("Key valid"))
		}
	}

	// If the caller didn't state a window, ask the provider for it. Best-effort by
	// design: a fetch that fails, or a provider that reports nothing, leaves the
	// window unset exactly as before — an agent running this must not fail because
	// a model list was unavailable. This is what makes the wizards' "the window
	// the provider reports" path work headlessly too.
	if *contextWindow == 0 && *modelMode != "pick" {
		var models []provider.ModelInfo
		var err error
		if len(prov.Models) > 0 {
			// Static catalogue, e.g. a subscription endpoint with one fixed
			// model and no /models route.
			models, err = prov.Catalogue(apiKey)
		} else if prov.OAuth {
			models, err = provider.FetchModelsOAuth(url, "", apiKey)
		} else {
			models, err = provider.FetchModels(url, "", apiKey)
		}
		if err == nil {
			if w := provider.ContextWindowFor(models, *model); w > 0 {
				*contextWindow = w
			}
		}
	}

	p := &profile.Profile{
		Name:                       name,
		ProviderID:                 *providerID,
		BaseURL:                    url,
		CreatedAt:                  createdAt, // preserved on --overwrite, empty otherwise
		OpusModel:                  *model,
		SonnetModel:                *sonnetModel,
		HaikuModel:                 *fastModel,
		SubagentModel:              *subagentModel,
		FableModel:                 *fableModel,
		ModelMode:                  *modelMode,
		AuthMode:                   authModeFor(prov),
		DisableNonessentialTraffic: &noTraffic,
		DisableExperimentalBetas:   &noBetas,
		DisableAttribution:         &noAttr,
		MinimalMode:                *minimal,
		IsolatedConfig:             *isolated,
	}

	if *contextWindow > 0 {
		p.MaxContextTokens = contextWindow
	}
	if *compactWindow > 0 {
		p.AutoCompactWindow = compactWindow
	}
	if *compactPct > 0 {
		p.AutoCompactPct = compactPct
	}
	if *maxTokens > 0 {
		p.MaxOutputTokens = maxTokens
	}
	if *effort != "" {
		p.EffortLevel = *effort
	}
	if *timeoutMs > 0 {
		p.TimeoutMs = timeoutMs
	}
	if *noThinking {
		p.DisableThinking = true
	}
	if *customHeaders != "" {
		p.CustomHeaders = make(map[string]string)
		for _, line := range strings.Split(*customHeaders, "\n") {
			parts := strings.SplitN(line, ": ", 2)
			if len(parts) == 2 {
				p.CustomHeaders[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
			}
		}
	}

	if err := profile.Save(p, apiKey); err != nil {
		fail(exitSave, "", fmt.Sprintf("failed to save: %v", err))
	}

	if *asJSON {
		out, _ := json.Marshal(addResult{OK: true, Profile: name, Path: profile.ProfileDir(name)})
		fmt.Println(string(out))
		return
	}
	fmt.Println(ui.Success(fmt.Sprintf("Profile %q saved", name)))
	fmt.Println(ui.NextStep("Launch it with:", "clavis "+name))
}

func printAddHelp(fs *flag.FlagSet) {
	fmt.Println(`clavis add — create a profile

Interactive:
  clavis add                     Launch the guided wizard (no flags)

Headless (for agents/CI — pass any flag to trigger this mode):
  clavis add --provider <id> --model <id> --key <k> [options]

Required:
  --provider <id>    Provider ID. See: clavis providers [--json]
  --model <id>       Primary model (the Opus tier; the session model)
  --model-mode pick  Bind nothing; ask for a model at every launch (interactive,
                     so the profile cannot be used by agents). Cannot be combined
                     with --model or the tier flags.
  API key from one of (most→least secure):
    --setup-token    run "claude setup-token" and capture what it prints (claude)
    --key-stdin      read from stdin
    --key-env <VAR>  read from an environment variable
    --key-file <path> read from a file
    --key <k>        literal (visible in ps/history — avoid on shared hosts)

Model tiers (all optional, each falls back to --model):
  --sonnet-model <id>      Sonnet tier
  --fast-model <id>        Fast/cheap tier
  --subagent-model <id>    Subagent tier
  --fable-model <id>       Fable tier

Common options:
  --alias <name>     Profile name (auto-generated if omitted)
  --base-url <url>   Endpoint (required only for --provider custom)
  --effort <level>   low|medium|high|xhigh|max|auto
  --no-thinking      Disable thinking tokens

  Token budget — three different things, best set in this order:
  --context-window <n>  The model's REAL context window (e.g. 128000, 1000000).
                     Claude Code only recognises claude-* model IDs and assumes
                     200k for anything else. This declares the truth, which is
                     what compaction is measured against.
  --compact-pct <n>  Compact at n% of that window (1-100)
  --compact-window <n>  Compact at an absolute token count. Claude Code clamps
                     this to the model's window, so it can't stand in for
                     --context-window: used alone on a 1M model it silences the
                     "unrecognised model" warning while the session stays
                     capped at 200k.
  --max-tokens <n> / --timeout <ms>
  --headers "K: v\nK2: v2"   Extra headers
  --isolated         Give this profile its own CLAUDE_CONFIG_DIR
                     (default: share your ~/.claude — MCP, agents, memory)
  --overwrite        Replace an existing profile of the same name (upsert)
  --bare             Minimal mode (fewer env vars)
  --json             Machine-readable result on stdout; errors as JSON on stderr

The key is always validated against the provider before the profile is saved.

Exit codes:
  0  saved         2  bad/missing flag     3  unknown provider / base URL
  4  name exists   5  key validation failed 6  save failed

Examples:
  clavis add --provider deepseek --model deepseek-flash --key-file ~/.dskey
  clavis add --provider custom --base-url https://api.x.com/anthropic \
    --model my-model --key sk-... --json`)
	_ = fs
}

func hasAnyFlag(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "---") {
			return true
		}
	}
	return false
}
