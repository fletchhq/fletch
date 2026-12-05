package ai

// Option configures one generation.
type Option func(*config)

type config struct {
	tools           []Tool
	maxSteps        int
	middleware      []Middleware
	observers       []Observer
	repair          int
	capture         bool
	system          string
	maxTokens       int
	temperature     *float64
	reasoning       *ReasoningOptions
	cache           CachePolicy
	provider        map[string]map[string]any
	toolChoice      ToolChoice
	approver        Approver
	searchThreshold int
	meta            map[string]string
}

func newConfig(opts []Option) *config {
	c := &config{maxSteps: 1, repair: 1, searchThreshold: DefaultToolSearchThreshold}
	for _, o := range opts {
		o(c)
	}
	return c
}

// WithTools offers tools to the model. Duplicate names fail the run.
func WithTools(ts ...Tool) Option { return func(c *config) { c.tools = append(c.tools, ts...) } }

// WithMaxSteps caps the model calls of a run, so the model can call tools
// and read their results up to n-1 times. Default 1: tools requested in
// the only step run, but the model does not see their results.
func WithMaxSteps(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxSteps = n
		}
	}
}

// WithMiddleware wraps each step. The first middleware is the outermost.
func WithMiddleware(mw ...Middleware) Option {
	return func(c *config) { c.middleware = append(c.middleware, mw...) }
}

// WithObserver reports the run to o. Observers see no prompt or answer
// text unless WithContentCapture is set.
func WithObserver(o Observer) Option {
	return func(c *config) {
		if o != nil {
			c.observers = append(c.observers, o)
		}
	}
}

// WithRepair sets how many times invalid structured output is sent back to
// the model with the validation errors. Default 1.
func WithRepair(n int) Option {
	return func(c *config) {
		if n >= 0 {
			c.repair = n
		}
	}
}

// WithContentCapture lets observers see prompts, answers, and tool input
// and output, after every Redact middleware has run.
func WithContentCapture() Option { return func(c *config) { c.capture = true } }

// WithSystem sets the system prompt.
func WithSystem(s string) Option { return func(c *config) { c.system = s } }

// WithMaxTokens caps the output tokens of each step.
func WithMaxTokens(n int) Option { return func(c *config) { c.maxTokens = n } }

// WithTemperature sets the sampling temperature.
func WithTemperature(t float64) Option { return func(c *config) { c.temperature = &t } }

// WithReasoning sets the thinking effort or budget.
func WithReasoning(r ReasoningOptions) Option { return func(c *config) { c.reasoning = &r } }

// WithCache marks prompt-cache breakpoints.
func WithCache(p CachePolicy) Option { return func(c *config) { c.cache |= p } }

// WithProviderOptions merges fields into the request body sent to
// provider, such as {"store": false} for "openai".
func WithProviderOptions(provider string, fields map[string]any) Option {
	return func(c *config) {
		if c.provider == nil {
			c.provider = map[string]map[string]any{}
		}
		m := c.provider[provider]
		if m == nil {
			m = map[string]any{}
			c.provider[provider] = m
		}
		for k, v := range fields {
			m[k] = v
		}
	}
}

// WithToolChoice says whether the model must call a tool.
func WithToolChoice(tc ToolChoice) Option { return func(c *config) { c.toolChoice = tc } }

// WithApprover decides tool calls that need approval. Without one, a run
// that reaches such a call stops with FinishApproval.
func WithApprover(a Approver) Option { return func(c *config) { c.approver = a } }

// WithToolSearchThreshold sets how many deferred tools a run holds before
// they load through tool search. Default DefaultToolSearchThreshold.
func WithToolSearchThreshold(n int) Option { return func(c *config) { c.searchThreshold = n } }

// WithMeta attaches labels to the run's steps and observer reports.
func WithMeta(kv map[string]string) Option {
	return func(c *config) {
		if c.meta == nil {
			c.meta = map[string]string{}
		}
		for k, v := range kv {
			c.meta[k] = v
		}
	}
}
