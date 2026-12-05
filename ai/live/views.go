package ailive

import "github.com/fletchhq/fletch/crest"

// MessageView is one chat message as the components render it.
type MessageView struct {
	Key string
	// Role is "user" or "assistant".
	Role  string
	Text  string
	Tools []ToolView
}

// ToolView is one tool call and, once it ran, its result.
type ToolView struct {
	ID     string
	Name   string
	Args   string
	Output string
	// State is "running", "done", or "error".
	State string
}

// ApprovalView is a tool call that waits for a decision.
type ApprovalView struct {
	ID   string
	Tool string
	Args string
	// CanDecide is set when the chat has an Authorize callback, so the
	// approve and reject controls render.
	CanDecide bool
}

// Message renders one message: its text and tool activity.
type Message struct {
	M MessageView
}

// ToolActivity renders one tool call.
type ToolActivity struct {
	T ToolView
}

// ApprovalCard renders a call that waits for a decision. Children hold the
// decision controls.
type ApprovalCard struct {
	A        ApprovalView
	Children crest.Component
}
