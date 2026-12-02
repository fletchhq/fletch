// Package events holds the pub/sub topics of TaskFlow.
package events

import "github.com/fletchhq/fletch/pubsub"

// TaskRef names one change of one task. Seq is the task's change counter
// after the change, so a view that already shows that Seq can skip it.
type TaskRef struct {
	ID      int64
	BoardID int64
	Seq     int64
}

// TaskChanged is published after a task is created or toggled.
var TaskChanged = pubsub.NewTopic[TaskRef]("task.changed")
