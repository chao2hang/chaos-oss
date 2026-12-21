// Credits: https://pkg.go.dev/github.com/rclone/rclone@v1.65.2/cmd/serve/s3
// Package s3 implements a fake s3 server for openlist
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"runtime/debug"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	log "github.com/sirupsen/logrus"
)

// maxReplicationQueueDepth bounds the background retry backlog. The
// queue is deliberately non-blocking for request handlers: once the
// backlog is full new items are dropped with an explicit log line
// instead of pinning S3 PUT/DELETE requests forever behind a stuck
// storage driver. 1024 matches the old buffered channel capacity.
const maxReplicationQueueDepth = 1024

// errAttemptHardTimeout marks an attempt abandoned because the worker's
// own wall-clock bound expired even though the storage driver ignored
// its context. Such targets are not retried again for the same item, so
// a permanently hung driver cannot accumulate leaked goroutines.
var errAttemptHardTimeout = errors.New("background replication attempt hard timeout")

// pendingPut represents an upload that needs (or may benefit from) a
// background retry on one or more target paths. The data has already been
// cached to a local temp file, so retries are cheap.
type pendingPut struct {
	bucket string
	object string // S3 object name, joined with the bucket path
	meta   map[string]string
	// cachedFile is the on-disk temp file holding the upload body. It is
	// deleted once all targets have been written successfully (or the
	// retry budget is exhausted).
	cachedFile string
	size       int64
	ctime      time.Time
	// targets are the paths that still need to receive the upload.
	targets []string
	// isDir marks trailing-slash placeholder uploads so the worker can
	// replicate the mkdir too.
	isDir bool
}

// replicationWorker drains pendingPut items and re-issues fs.PutDirectly
// calls for any failed targets, with exponential backoff. It also tracks
// in-flight items so the upload path can hand off cleanup responsibility.
//
// The queue is a mutex-protected slice rather than a buffered channel:
// Enqueue and Cancel must never block a request goroutine, even when the
// single drain goroutine is pinned by a misbehaving driver or a
// concurrent Cancel races with Enqueue.
type replicationWorker struct {
	mu       sync.Mutex
	queue    []*pendingPut
	wg       sync.WaitGroup
	stop     chan struct{}
	notify   chan struct{}
	once     sync.Once
	stopOnce sync.Once
	stopped  bool
}

func newReplicationWorker() *replicationWorker {
	return &replicationWorker{
		notify: make(chan struct{}, 1),
		stop:   make(chan struct{}),
	}
}

var repWorker = newReplicationWorker()

// Start launches the background replication worker. It is safe to call
// multiple times; only the first call starts the goroutine.
func (w *replicationWorker) Start() {
	w.once.Do(func() {
		w.wg.Add(1)
		go w.run()
	})
}

// Stop signals the worker to drain the queue and exit. Pending items are
// processed with a short grace period; after that the temp files are
// removed even if some paths were never reached.
func (w *replicationWorker) Stop() {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.stopped = true
		w.mu.Unlock()
		close(w.stop)
	})
	w.wg.Wait()
}

func (w *replicationWorker) isStopped() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

// Enqueue schedules a pending put for background replication. The temp
// file ownership is transferred to the worker; the upload path must not
// delete it itself once it returns.
//
// Enqueue never blocks the caller: if the worker is stopped or the queue
// is full, the temp file is removed and an error is logged so the S3
// request can still complete within its own deadline.
func (w *replicationWorker) Enqueue(p *pendingPut) {
	if p == nil || len(p.targets) == 0 {
		if p != nil {
			_ = os.Remove(p.cachedFile)
		}
		return
	}
	w.Start()
	w.mu.Lock()
	if w.stopped || len(w.queue) >= maxReplicationQueueDepth {
		stopped := w.stopped
		depth := len(w.queue)
		w.mu.Unlock()
		_ = os.Remove(p.cachedFile)
		log.Errorf("[s3-replicate] dropping background replication for bucket=%s object=%s size=%d: queue stopped=%v depth=%d/%d targets=%v",
			p.bucket, p.object, p.size, stopped, depth, maxReplicationQueueDepth, p.targets)
		return
	}
	w.queue = append(w.queue, p)
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// ReplicationQueueDepth reports how many replication retries are
// pending (observability).
func ReplicationQueueDepth() int {
	repWorker.mu.Lock()
	defer repWorker.mu.Unlock()
	return len(repWorker.queue)
}

// Cancel removes any queued replication items matching bucket/object and
// deletes their temp files. It never blocks on the worker goroutine.
func (w *replicationWorker) Cancel(bucket, object string) {
	var removed []*pendingPut
	w.mu.Lock()
	kept := w.queue[:0]
	for _, p := range w.queue {
		if p.bucket == bucket && p.object == object {
			removed = append(removed, p)
		} else {
			kept = append(kept, p)
		}
	}
	for i := len(kept); i < len(w.queue); i++ {
		w.queue[i] = nil
	}
	w.queue = kept
	w.mu.Unlock()
	for _, p := range removed {
		_ = os.Remove(p.cachedFile)
	}
}

func (w *replicationWorker) pop() *pendingPut {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.queue) == 0 {
		return nil
	}
	p := w.queue[0]
	w.queue[0] = nil
	w.queue = w.queue[1:]
	if len(w.queue) == 0 {
		// Release the backing array of large drained queues.
		w.queue = nil
	}
	return p
}

func (w *replicationWorker) run() {
	defer wgRecover(&w.wg)
	defer w.wg.Done()
	for {
		if w.isStopped() {
			w.drain(2 * time.Second)
			return
		}
		p := w.pop()
		if p == nil {
			select {
			case <-w.stop:
				w.drain(2 * time.Second)
				return
			case <-w.notify:
			}
			continue
		}
		grace := backgroundBudget(p.size)
		if w.isStopped() {
			grace = 2 * time.Second
		}
		w.processWithGrace(p, grace)
	}
}

func (w *replicationWorker) drain(grace time.Duration) {
	for {
		p := w.pop()
		if p == nil {
			return
		}
		w.processWithGrace(p, grace)
	}
}

// wgRecover is a helper that turns a panic in the worker goroutine into
// a logged error instead of crashing the process. The temp file
// ownership of the in-flight pendingPut stays with the worker and is
// cleaned up by processWithGrace's own defer chain.
func wgRecover(wg *sync.WaitGroup) {
	if r := recover(); r != nil {
		log.Errorf("[s3-replicate] worker goroutine panicked: %v\n%s", r, debug.Stack())
		// wg.Done is in the caller's defer; this defer is registered
		// first, so wg.Done still runs after we return.
		_ = wg
	}
}

// replicationGrace returns the configured background retry grace period
// (clamped to a sensible range). Operators tune this in the admin UI
// to balance fast failure reporting against retry tolerance.
func replicationGrace() time.Duration {
	v := setting.GetInt(conf.S3ReplicationGraceSeconds, 30)
	if v <= 0 {
		return 30 * time.Second
	}
	if v > 600 {
		v = 600
	}
	return time.Duration(v) * time.Second
}

// attemptTimeout bounds a single background replication attempt: the
// configured grace as a base plus a size allowance. Re-uploading a
// 100 MB raw photo through a netdisk API routinely takes minutes; the
// old fixed 30 s deadline turned every large background copy into a
// guaranteed context deadline exceeded (issue #9).
func attemptTimeout(size int64) time.Duration {
	return replicationGrace() + sizeAllowance(size)
}

// backgroundBudget is the total wall-clock a single pendingPut may spend
// in the worker: one size-aware attempt plus a full extra grace window,
// so targets that fail fast still get meaningful retries before the
// temp file is released.
func backgroundBudget(size int64) time.Duration {
	return attemptTimeout(size) + replicationGrace()
}

// replicateAttemptFn is the single-attempt hook used by
// processWithGrace; tests substitute fakes to drive the retry loop.
var replicateAttemptFn = func(w *replicationWorker, p *pendingPut, target string) error {
	return w.attempt(p, target)
}

// runAttemptWithBudget runs one attempt under a hard wall-clock bound.
// Storage drivers that ignore their context must not pin the worker
// forever: on expiry the attempt is abandoned and the caller drops that
// target instead of retrying it. The abandoned goroutine unwinds when
// the driver eventually returns; drivers that ignore ctx forever leave
// one goroutine per abandoned target. The goroutine's panics are
// converted to errors so a faulty driver cannot crash the process.
func runAttemptWithBudget(w *replicationWorker, p *pendingPut, target string, budget time.Duration) error {
	if budget <= 0 {
		return fmt.Errorf("%w after %s", errAttemptHardTimeout, budget)
	}
	resultCh := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				resultCh <- fmt.Errorf("storage driver panic on path %s: %v", target, r)
			}
		}()
		resultCh <- replicateAttemptFn(w, p, target)
	}()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case err := <-resultCh:
		return err
	case <-timer.C:
		return fmt.Errorf("%w: target=%s after %s", errAttemptHardTimeout, target, budget)
	}
}

// processWithGrace retries a single pending put with backoff and a
// soft deadline. When the deadline expires the remaining targets are
// dropped and the temp file is cleaned up. A panic from a faulty
// storage driver is caught and reported so the worker keeps draining
// the queue (and the temp file is still removed).
func (w *replicationWorker) processWithGrace(p *pendingPut, grace time.Duration) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("[s3-replicate] panic while replicating bucket=%s object=%s: %v\n%s",
				p.bucket, p.object, r, debug.Stack())
		}
		// Always clean up the temp file: either the upload landed on
		// every path, the grace window expired, or the worker crashed.
		_ = os.Remove(p.cachedFile)
	}()
	deadline := time.Now().Add(grace)
	backoff := 500 * time.Millisecond
	const maxBackoff = 30 * time.Second
	for len(p.targets) > 0 && time.Now().Before(deadline) {
		if w.isStopped() {
			// hard shutdown: do not retry, but still clean up
			p.targets = nil
			break
		}
		var remaining []string
		for i, target := range p.targets {
			if !time.Now().Before(deadline) {
				remaining = append(remaining, p.targets[i:]...)
				break
			}
			start := time.Now()
			budget := attemptTimeout(p.size)
			if rem := time.Until(deadline); rem < budget {
				budget = rem
			}
			err := runAttemptWithBudget(w, p, target, budget)
			if err != nil {
				if p.bucket != "" {
					probesFor(p.bucket).get(target).recordFailure()
				}
				if errors.Is(err, errAttemptHardTimeout) {
					// Drop only the driver that ignored both ctx and our
					// wall-clock bound; other targets still get their turn.
					log.Errorf("[s3-replicate] DATA LOSS: bucket=%s object=%s target=%s abandoned after hard timeout: %v",
						p.bucket, p.object, target, err)
					continue
				}
				logf("background replicate to %s failed: %v (will retry)", target, err)
				remaining = append(remaining, target)
			} else {
				logf("background replicate to %s succeeded", target)
				if p.bucket != "" {
					probesFor(p.bucket).get(target).recordSuccess(time.Since(start))
				}
			}
		}
		p.targets = remaining
		if len(p.targets) == 0 {
			break
		}
		// wait before next round, never past the overall deadline
		wait := backoff
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if wait <= 0 {
			break
		}
		select {
		case <-time.After(wait):
		case <-w.stop:
			p.targets = nil
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
	if len(p.targets) > 0 {
		// Surface the data-loss window to operators: clients got a
		// successful PUT response, but these targets never received
		// the object. The temp file is now gone, so the only recovery
		// path is re-uploading manually.
		log.Errorf("[s3-replicate] DATA LOSS: bucket=%s object=%s size=%d: %d path(s) still missing after grace=%s: %v",
			p.bucket, p.object, p.size, len(p.targets), grace, p.targets)
	}
}

// attempt performs a single background put against the given target path.
// The file is streamed from the cached temp file.
func (w *replicationWorker) attempt(p *pendingPut, target string) error {
	// Per-attempt deadline scales with the object size (issue #9); the
	// worker-wide backgroundBudget still bounds the whole item.
	ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout(p.size))
	defer cancel()

	fmeta, _ := op.GetNearestMeta(target)
	ctx = context.WithValue(ctx, conf.MetaKey, fmeta)
	ctx = context.WithValue(ctx, conf.SkipHookKey, struct{}{})

	fp := path.Join(target, p.object)
	var reqPath string
	if p.isDir {
		reqPath = fp + "/"
	} else {
		reqPath = path.Dir(fp)
	}
	// Ensure the parent directory exists; best effort.
	if _, err := fs.Get(ctx, reqPath, &fs.GetArgs{}); err != nil {
		if !errs.IsObjectNotFound(err) {
			// not a missing path: skip mkdir and let Put fail
		} else {
			if mkErr := fs.MakeDir(ctx, reqPath); mkErr != nil {
				return mkErr
			}
		}
	}
	if p.isDir {
		return nil
	}
	f, err := os.Open(p.cachedFile)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	obj := &stream.FileStream{
		Obj: &model.Object{
			Name:     path.Base(fp),
			Size:     p.size,
			Modified: p.ctime,
			Ctime:    p.ctime,
			IsFolder: false,
		},
		Reader:   f,
		Mimetype: p.meta["Content-Type"],
	}
	return fs.PutDirectly(ctx, reqPath, obj, true)
}
