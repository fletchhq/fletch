module example.com/standalone-ai

go 1.27

require (
	github.com/fletchhq/fletch/ai v0.2.0
	github.com/fletchhq/fletch/ai/agent v0.2.0
	github.com/fletchhq/fletch/ai/mcp v0.2.0
	github.com/fletchhq/fletch/ai/openai v0.2.0
)

require (
	github.com/fletchhq/fletch/audit v0.2.0 // indirect
	github.com/fletchhq/fletch/cli v0.2.0 // indirect
	github.com/fletchhq/fletch/pubsub v0.2.0 // indirect
	github.com/fletchhq/fletch/quiver v0.2.0 // indirect
)

replace github.com/fletchhq/fletch/ai => ../../ai

replace github.com/fletchhq/fletch/ai/agent => ../../ai/agent

replace github.com/fletchhq/fletch/ai/mcp => ../../ai/mcp

replace github.com/fletchhq/fletch/ai/openai => ../../ai/openai

replace github.com/fletchhq/fletch/audit => ../../audit

replace github.com/fletchhq/fletch/cli => ../../cli

replace github.com/fletchhq/fletch/pubsub => ../../pubsub

replace github.com/fletchhq/fletch/quiver => ../../quiver
