//go:build agent

// Package agent is the session manager of the built-in chat agent
// (curral serve --agent agent.yaml): it maps the people who write to the bot
// on Slack or Telegram to curral identities, runs one Pi process (pi --mode
// rpc) per conversation against the server's loopback listener, relays the
// work in progress and the answers back to the chat, and holds the semantic
// document writes the agent proposes until a person approves them.
package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/config"
)

// Defaults for the optional settings of the agent file.
const (
	DefaultPiBin              = "pi"
	DefaultIdleTimeout        = 30 * time.Minute
	DefaultTurnTimeout        = 10 * time.Minute
	DefaultMaxSessions        = 8
	DefaultMaxSessionsPerUser = 3
	// MinSessionRetention is the shortest session_retention: shorter, a
	// typo (10s for 10d) would delete histories under people's feet.
	MinSessionRetention = time.Hour
)

// Config is the content of the --agent file.
type Config struct {
	// Model is the Pi model pattern ("provider/id" or an id Pi resolves);
	// Provider optionally narrows the lookup, as pi --provider does.
	Model    string `yaml:"model"`
	Provider string `yaml:"provider"`
	// PiBin is the pi executable, a path or a name looked up in PATH.
	PiBin string `yaml:"pi_bin"`
	// SessionDir keeps the conversations, so a conversation stopped for
	// being idle (or by a restart) is resumed on the next message.
	SessionDir         string        `yaml:"session_dir"`
	IdleTimeout        time.Duration `yaml:"idle_timeout"`
	TurnTimeout        time.Duration `yaml:"turn_timeout"`
	MaxSessions        int           `yaml:"max_sessions"`
	MaxSessionsPerUser int           `yaml:"max_sessions_per_user"`
	// SessionRetention deletes a conversation's stored history (and what
	// was set aside under discarded/) once it has been idle this long; 0
	// keeps it forever.
	SessionRetention time.Duration `yaml:"session_retention"`
	// DocsWrite lets the agent propose semantic document writes; without
	// it, proposals are refused before anyone is asked.
	DocsWrite bool `yaml:"docs_write"`
	// PromptFile is appended to the built-in system prompt: the place for
	// what the operator knows about this server's data and its people.
	PromptFile string `yaml:"prompt_file"`
	// ChartExtension is the entry file of the chart extension (loaded with
	// pi -e). Empty or missing: the agent runs without the chart tool.
	ChartExtension string `yaml:"chart_extension"`
	// Env names extra environment variables passed to the Pi processes
	// (a proxy, a cloud profile, another provider's key), beyond PATH, the
	// credential variables of the configured provider and the agent's own
	// two. A variable the file uses for a chat token is refused.
	Env []string `yaml:"env"`

	Slack    *SlackConfig    `yaml:"slack"`
	Telegram *TelegramConfig `yaml:"telegram"`

	// Prompt is the content of PromptFile, read by Load.
	Prompt string `yaml:"-"`
	// EnvRefs lists the environment variables the chat tokens reference.
	// Once the channels hold the tokens the server removes them from its
	// environment, as it does the catalog's: nothing that can read the
	// environment later (a Pi process included, see childEnv) finds them.
	// LoadReload keeps the tokens it already holds when they are gone.
	EnvRefs []string `yaml:"-"`
}

// SlackConfig is the Slack app: an app-level token (xapp-, Socket Mode) and
// a bot token (xoxb-), and who may talk to the agent there.
type SlackConfig struct {
	AppToken string `yaml:"app_token"`
	BotToken string `yaml:"bot_token"`
	// Users maps a Slack user id (U0123ABCD) to a curral subject.
	Users map[string]string `yaml:"users"`
}

// TelegramConfig is the Telegram bot token and who may talk to the agent.
type TelegramConfig struct {
	BotToken string `yaml:"bot_token"`
	// Users maps a numeric Telegram user id to a curral subject.
	Users map[string]string `yaml:"users"`
}

// Subject returns the curral subject the person with this channel user id
// is mapped to, or "" when they are not mapped.
func (c *Config) Subject(channel, userID string) string {
	var users map[string]string
	switch channel {
	case agentapi.ChannelSlack:
		if c.Slack != nil {
			users = c.Slack.Users
		}
	case agentapi.ChannelTelegram:
		if c.Telegram != nil {
			users = c.Telegram.Users
		}
	}
	return users[userID]
}

// Subjects lists every subject the file maps someone to, sorted, so the
// server (or curral check) can warn about those without a role.
func (c *Config) Subjects() []string {
	seen := map[string]bool{}
	if c.Slack != nil {
		for _, s := range c.Slack.Users {
			seen[s] = true
		}
	}
	if c.Telegram != nil {
		for _, s := range c.Telegram.Users {
			seen[s] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

var (
	slackUserRe     = regexp.MustCompile(`^[UW][A-Z0-9]{2,}$`)
	telegramUserRe  = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	telegramTokenRe = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,}$`)
	envNameRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	envRefRe        = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)`)
)

// Load reads and validates an agent file. Token values may reference the
// environment as ${VAR} or ${VAR:-default}, as in the catalog file; a
// missing variable is an error. Relative paths (session_dir, prompt_file,
// chart_extension, and pi_bin when it holds a slash) are resolved against
// the file's directory.
func Load(path string) (*Config, error) { return load(path, nil) }

// LoadReload is Load for a SIGHUP reload of the file prev was loaded from.
// The variables the chat tokens referenced are gone by then (see EnvRefs),
// so a token whose every variable is one of prev's and is no longer set
// keeps prev's value instead of failing the reload: the channels hold their
// tokens until a restart anyway. A token now referencing a variable prev
// did not, or written out in the file, is read as Load reads it, so a
// change of token is still seen (and reported as needing a restart).
func LoadReload(path string, prev *Config) (*Config, error) {
	keep := map[string]string{}
	if prev != nil {
		if prev.Slack != nil {
			keep["slack.app_token"], keep["slack.bot_token"] = prev.Slack.AppToken, prev.Slack.BotToken
		}
		if prev.Telegram != nil {
			keep["telegram.bot_token"] = prev.Telegram.BotToken
		}
	}
	var refs []string
	if prev != nil {
		refs = prev.EnvRefs
	}
	return load(path, func(field string, names []string) (string, bool) {
		v, ok := keep[field]
		if !ok || len(names) == 0 {
			return "", false
		}
		for _, n := range names {
			if _, set := os.LookupEnv(n); set || !slices.Contains(refs, n) {
				return "", false
			}
		}
		return v, true
	})
}

// keepFunc decides, for a token field whose value references the variables
// names, whether to use a value already held instead of expanding it.
type keepFunc func(field string, names []string) (string, bool)

func load(path string, keep keepFunc) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := Config{MaxSessionsPerUser: DefaultMaxSessionsPerUser}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: empty file", path)
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.expand(keep); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.resolvePaths(filepath.Dir(path))
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.PromptFile != "" {
		p, err := os.ReadFile(c.PromptFile)
		if err != nil {
			return nil, fmt.Errorf("%s: prompt_file: %w", path, err)
		}
		c.Prompt = strings.TrimSpace(string(p))
	}
	return &c, nil
}

// expand applies ${ENV} expansion to the token values, recording the names.
// keep, when set, may supply a value held from before instead (LoadReload).
func (c *Config) expand(keep keepFunc) error {
	refs := map[string]bool{}
	exp := func(field string, v *string) error {
		var names []string
		for _, m := range envRefRe.FindAllStringSubmatch(*v, -1) {
			refs[m[1]] = true
			names = append(names, m[1])
		}
		if keep != nil {
			if held, ok := keep(field, names); ok {
				*v = held
				return nil
			}
		}
		s, err := config.ExpandEnv(*v)
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		*v = s
		return nil
	}
	if c.Slack != nil {
		if err := exp("slack.app_token", &c.Slack.AppToken); err != nil {
			return err
		}
		if err := exp("slack.bot_token", &c.Slack.BotToken); err != nil {
			return err
		}
	}
	if c.Telegram != nil {
		if err := exp("telegram.bot_token", &c.Telegram.BotToken); err != nil {
			return err
		}
	}
	for name := range refs {
		c.EnvRefs = append(c.EnvRefs, name)
	}
	sort.Strings(c.EnvRefs)
	return nil
}

func (c *Config) resolvePaths(dir string) {
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	c.SessionDir = abs(c.SessionDir)
	c.PromptFile = abs(c.PromptFile)
	c.ChartExtension = abs(c.ChartExtension)
	if strings.ContainsRune(c.PiBin, filepath.Separator) || strings.ContainsRune(c.PiBin, '/') {
		c.PiBin = abs(c.PiBin)
	}
}

func (c *Config) validate() error {
	c.Model = strings.TrimSpace(c.Model)
	if c.Model == "" {
		return fmt.Errorf("model is required (a Pi model such as anthropic/claude-sonnet-4-5)")
	}
	if strings.ContainsAny(c.Model+c.Provider, " \t\r\n") {
		return fmt.Errorf("model and provider must not contain spaces")
	}
	if c.PiBin == "" {
		c.PiBin = DefaultPiBin
	}
	if c.SessionDir == "" {
		return fmt.Errorf("session_dir is required (where conversations are kept between messages)")
	}
	switch {
	case c.IdleTimeout == 0:
		c.IdleTimeout = DefaultIdleTimeout
	case c.IdleTimeout < 10*time.Second:
		return fmt.Errorf("idle_timeout %s is too short (at least 10s)", c.IdleTimeout)
	}
	switch {
	case c.TurnTimeout == 0:
		c.TurnTimeout = DefaultTurnTimeout
	case c.TurnTimeout < 5*time.Second:
		return fmt.Errorf("turn_timeout %s is too short (at least 5s)", c.TurnTimeout)
	}
	switch {
	case c.MaxSessions == 0:
		c.MaxSessions = DefaultMaxSessions
	case c.MaxSessions < 0 || c.MaxSessions > 1000:
		return fmt.Errorf("max_sessions %d is out of range (1 to 1000)", c.MaxSessions)
	}
	if c.MaxSessionsPerUser < 0 {
		return fmt.Errorf("max_sessions_per_user %d is negative (0 disables the per-user limit)", c.MaxSessionsPerUser)
	}
	for _, name := range c.Env {
		if !envNameRe.MatchString(name) {
			return fmt.Errorf("env: invalid variable name %q", name)
		}
		if name == "HOME" || name == "PATH" || strings.HasPrefix(name, "CURRAL_") || strings.HasPrefix(name, "PI_") {
			return fmt.Errorf("env: %s is set by curral and cannot be passed through", name)
		}
		// Pi processes run what the model decides: a chat token in their
		// environment would let a prompt-injected model act as the bot.
		if slices.Contains(c.EnvRefs, name) {
			return fmt.Errorf("env: %s holds a chat token in this file and cannot be passed through", name)
		}
	}
	switch {
	case c.SessionRetention < 0:
		return fmt.Errorf("session_retention %s is negative (0 keeps conversations forever)", c.SessionRetention)
	case c.SessionRetention > 0 && c.SessionRetention < MinSessionRetention:
		return fmt.Errorf("session_retention %s is too short (at least %s, or 0 to keep conversations forever)", c.SessionRetention, MinSessionRetention)
	}
	if c.Slack == nil && c.Telegram == nil {
		return fmt.Errorf("no channel configured: add a slack or a telegram section")
	}
	if s := c.Slack; s != nil {
		if s.AppToken == "" || s.BotToken == "" {
			return fmt.Errorf("slack: app_token and bot_token are required")
		}
		if !strings.HasPrefix(s.AppToken, "xapp-") {
			return fmt.Errorf("slack: app_token must be an app-level token (xapp-...) with connections:write")
		}
		if !strings.HasPrefix(s.BotToken, "xoxb-") {
			return fmt.Errorf("slack: bot_token must be a bot token (xoxb-...)")
		}
		if err := validUsers("slack", s.Users, slackUserRe, "a Slack user id such as U0123ABCD"); err != nil {
			return err
		}
	}
	if t := c.Telegram; t != nil {
		if t.BotToken == "" {
			return fmt.Errorf("telegram: bot_token is required")
		}
		if !telegramTokenRe.MatchString(t.BotToken) {
			return fmt.Errorf("telegram: bot_token does not look like a bot token (123456:ABC...)")
		}
		if err := validUsers("telegram", t.Users, telegramUserRe, "a numeric Telegram user id"); err != nil {
			return err
		}
	}
	return nil
}

func validUsers(channel string, users map[string]string, re *regexp.Regexp, what string) error {
	if len(users) == 0 {
		return fmt.Errorf("%s: users is empty, so nobody could talk to the agent; map %s to a curral subject", channel, what)
	}
	keys := make([]string, 0, len(users))
	for k := range users {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, id := range keys {
		subject := strings.TrimSpace(users[id])
		if !re.MatchString(id) {
			return fmt.Errorf("%s: users: %q is not %s", channel, id, what)
		}
		if subject == "" || subject != users[id] || strings.ContainsAny(subject, "\r\n\x00") || len(subject) > 256 {
			return fmt.Errorf("%s: users: %s needs a subject (the identity matched by the users file's identities)", channel, id)
		}
	}
	return nil
}

// chatTokens lists the Slack and Telegram tokens the file configures.
func (c *Config) chatTokens() []string {
	var out []string
	if c.Slack != nil {
		out = append(out, c.Slack.AppToken, c.Slack.BotToken)
	}
	if c.Telegram != nil {
		out = append(out, c.Telegram.BotToken)
	}
	return out
}

// ChartExtensionPath returns the chart extension entry file when it is set
// and exists, and otherwise "" with the reason, for a warning in the log.
func (c *Config) ChartExtensionPath() (path, reason string) {
	if c.ChartExtension == "" {
		return "", "chart_extension is not set"
	}
	// Pi also loads a directory (holding package.json or index.ts), so
	// existence is all that is checked; a missing path would make pi exit.
	if _, err := os.Stat(c.ChartExtension); err != nil {
		return "", fmt.Sprintf("chart_extension %s: %v", c.ChartExtension, err)
	}
	return c.ChartExtension, ""
}

// providerCreds lists, by Pi provider id, the environment variables that
// provider reads its credentials and settings from (pi 1.10.0: pi --help,
// docs/providers.md, and which variables make pi --list-models offer the
// provider). keys are those of them that authenticate on their own; one at
// least must be set, or the provider cannot be used.
var providerCreds = map[string]struct{ keys, vars []string }{
	"anthropic":                     {keys: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN"}},
	"ant-ling":                      {keys: []string{"ANT_LING_API_KEY"}},
	"openai":                        {keys: []string{"OPENAI_API_KEY"}},
	"azure":                         {keys: []string{"AZURE_OPENAI_API_KEY"}, vars: azureVars},
	"azure-openai-responses":        {keys: []string{"AZURE_OPENAI_API_KEY"}, vars: azureVars},
	"deepseek":                      {keys: []string{"DEEPSEEK_API_KEY"}},
	"nvidia":                        {keys: []string{"NVIDIA_API_KEY"}},
	"google":                        {keys: []string{"GEMINI_API_KEY"}},
	"google-vertex":                 {keys: []string{"GOOGLE_CLOUD_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"}, vars: []string{"GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"}},
	"github-copilot":                {keys: []string{"COPILOT_GITHUB_TOKEN"}},
	"mistral":                       {keys: []string{"MISTRAL_API_KEY"}},
	"groq":                          {keys: []string{"GROQ_API_KEY"}},
	"cerebras":                      {keys: []string{"CEREBRAS_API_KEY"}},
	"xai":                           {keys: []string{"XAI_API_KEY"}},
	"openrouter":                    {keys: []string{"OPENROUTER_API_KEY"}},
	"vercel-ai-gateway":             {keys: []string{"AI_GATEWAY_API_KEY"}},
	"zai":                           {keys: []string{"ZAI_API_KEY"}},
	"zai-coding-cn":                 {keys: []string{"ZAI_CODING_CN_API_KEY"}},
	"opencode":                      {keys: []string{"OPENCODE_API_KEY"}},
	"opencode-go":                   {keys: []string{"OPENCODE_API_KEY"}},
	"radius":                        {keys: []string{"RADIUS_API_KEY"}},
	"huggingface":                   {keys: []string{"HF_TOKEN"}},
	"fireworks":                     {keys: []string{"FIREWORKS_API_KEY"}},
	"together":                      {keys: []string{"TOGETHER_API_KEY"}},
	"baseten":                       {keys: []string{"BASETEN_API_KEY"}},
	"kimi-coding":                   {keys: []string{"KIMI_API_KEY"}},
	"meta":                          {keys: []string{"META_API_KEY"}},
	"minimax":                       {keys: []string{"MINIMAX_API_KEY"}},
	"minimax-cn":                    {keys: []string{"MINIMAX_CN_API_KEY"}},
	"moonshotai":                    {keys: []string{"MOONSHOT_API_KEY"}},
	"moonshotai-cn":                 {keys: []string{"MOONSHOT_API_KEY"}},
	"qwen-token-plan":               {keys: []string{"QWEN_TOKEN_PLAN_TEAM_API_KEY"}},
	"qwen-token-plan-cn":            {keys: []string{"QWEN_TOKEN_PLAN_TEAM_CN_API_KEY"}},
	"qwen-token-plan-individual":    {keys: []string{"QWEN_TOKEN_PLAN_INDIVIDUAL_API_KEY"}},
	"qwen-token-plan-individual-cn": {keys: []string{"QWEN_TOKEN_PLAN_INDIVIDUAL_CN_API_KEY"}},
	"xiaomi":                        {keys: []string{"XIAOMI_API_KEY"}},
	"xiaomi-token-plan-cn":          {keys: []string{"XIAOMI_TOKEN_PLAN_CN_API_KEY"}},
	"xiaomi-token-plan-ams":         {keys: []string{"XIAOMI_TOKEN_PLAN_AMS_API_KEY"}},
	"xiaomi-token-plan-sgp":         {keys: []string{"XIAOMI_TOKEN_PLAN_SGP_API_KEY"}},
	"cloudflare-workers-ai":         {keys: []string{"CLOUDFLARE_API_KEY"}, vars: []string{"CLOUDFLARE_ACCOUNT_ID"}},
	"cloudflare-ai-gateway":         {keys: []string{"CLOUDFLARE_API_KEY"}, vars: []string{"CLOUDFLARE_ACCOUNT_ID", "CLOUDFLARE_GATEWAY_ID"}},
	"amazon-bedrock": {
		keys: []string{"AWS_BEARER_TOKEN_BEDROCK", "AWS_ACCESS_KEY_ID", "AWS_PROFILE",
			"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_WEB_IDENTITY_TOKEN_FILE"},
		vars: []string{"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION",
			"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME"},
	},
}

var azureVars = []string{"AZURE_OPENAI_BASE_URL", "AZURE_OPENAI_RESOURCE_NAME", "AZURE_OPENAI_API_VERSION", "AZURE_OPENAI_DEPLOYMENT_NAME_MAP"}

// ProviderName is the Pi provider the agent uses: provider when set, else
// the part of model before its first "/", else "" (an id Pi resolves).
func (c *Config) ProviderName() string {
	if c.Provider != "" {
		return c.Provider
	}
	if p, _, ok := strings.Cut(c.Model, "/"); ok {
		return p
	}
	return ""
}

// ProviderEnv lists the variables of the configured provider's credentials
// and settings, the only provider variables a Pi process receives besides
// those env names. Credentials of other providers, the AWS_* variables of
// a lake catalog among them, never reach it unless env lists them.
func (c *Config) ProviderEnv() []string {
	pc := providerCreds[c.ProviderName()]
	return append(append([]string(nil), pc.keys...), pc.vars...)
}

// CredentialWarning says why the Pi processes may be unable to reach the
// model, "" when nothing is amiss: the provider cannot be told from model
// and provider, curral does not know its variables, or none of its key
// variables is set (in the environment, by name in env counting too).
func (c *Config) CredentialWarning() string {
	name := c.ProviderName()
	if name == "" {
		return fmt.Sprintf("model %q names no provider, so no provider credential is passed to pi; write it as provider/id or set provider, or list the credential variables in env", c.Model)
	}
	pc, ok := providerCreds[name]
	if !ok {
		return fmt.Sprintf("provider %q is not one curral knows the credential variables of, so none is passed to pi; list them in env", name)
	}
	for _, k := range pc.keys {
		if v, set := os.LookupEnv(k); set && v != "" {
			return ""
		}
	}
	return fmt.Sprintf("none of the credential variables of provider %q is set (%s); pi will not reach the model", name, strings.Join(pc.keys, ", "))
}
