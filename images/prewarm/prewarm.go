// Package prewarm makes image variants in a quiver job, so the first visitor
// after an upload does not wait for encodes. It is the only place images and
// quiver meet; neither module imports the other.
//
//	prewarm.Register(queue, imgs)
//	// after storing an upload:
//	prewarm.Enqueue(ctx, queue, images.Stored(key), "avatar")
package prewarm

import (
	"context"
	"errors"
	"fmt"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/quiver"
)

// ErrNotPrewarmer is returned by Register for a Service that cannot make
// variants ahead of time, such as a hosted one.
var ErrNotPrewarmer = errors.New("prewarm: the image service cannot prewarm variants")

// Job is the payload of a prewarm job.
type Job struct {
	RefKind string   `json:"ref_kind"`
	RefKey  string   `json:"ref_key"`
	Presets []string `json:"presets,omitempty"`
}

// Kind names the job type in the queue.
func (Job) Kind() string { return "images.prewarm" }

// Ref returns the image the job prewarms.
func (j Job) Ref() (images.Ref, error) {
	if j.RefKey == "" {
		return images.Ref{}, errors.New("prewarm: job has no image key")
	}
	switch images.RefKind(j.RefKind) {
	case images.KindStatic:
		return images.Static(j.RefKey), nil
	case images.KindStored:
		return images.Stored(j.RefKey), nil
	case images.KindRemote:
		return images.Remote(j.RefKey), nil
	}
	return images.Ref{}, fmt.Errorf("prewarm: unknown image kind %q", j.RefKind)
}

// Register handles prewarm jobs on q with svc. A failed prewarm is retried
// with the queue's backoff; variants made before the failure are kept.
func Register(q quiver.Queue, svc images.Service) error {
	pw, ok := svc.(images.Prewarmer)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotPrewarmer, svc.Describe().Provider)
	}
	quiver.Handle(q, func(ctx context.Context, job *quiver.Job[Job]) error {
		j := job.Args
		ref, err := j.Ref()
		if err != nil {
			return err
		}
		return pw.Prewarm(ctx, ref, j.Presets...)
	})
	return nil
}

// Enqueue adds a job that makes every variant of ref for the named presets,
// or for all presets when none is named.
func Enqueue(ctx context.Context, q quiver.Queue, ref images.Ref, presets ...string) error {
	if ref.IsZero() {
		return errors.New("prewarm: empty ref")
	}
	_, err := quiver.Enqueue(ctx, q, Job{RefKind: string(ref.Kind()), RefKey: ref.Key(), Presets: presets})
	return err
}
