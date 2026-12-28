package ocr

import (
	"context"
	"image"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Job describes one uncompressed frame queued for asynchronous OCR.
type Job struct {
	FrameID     string
	SegmentID   string
	FrameIndex  int
	CapturedAt  time.Time
	AppName     string
	WindowTitle string
	Image       image.Image
	Languages   []string
}

// CompletedJob carries the outcome of an async OCR job.
type CompletedJob struct {
	Job    Job
	Result Result
	Err    error
}

// QueueStats exposes live metrics for status snapshots and tests.
type QueueStats struct {
	Engine        string `json:"engine"`
	QueueDepth    int    `json:"queue_depth"`
	Enqueued      int64  `json:"enqueued"`
	Processed     int64  `json:"processed"`
	Failed        int64  `json:"failed"`
	Dropped       int64  `json:"dropped"`
	LastLatencyMS int64  `json:"last_latency_ms"`
}

// QueueOptions configures the async OCR worker queue.
type QueueOptions struct {
	Engine       Engine
	Workers      int           // default 1 (Vision already utilizes ANE/multi-core)
	QueueSize    int           // default 8
	Languages    []string      // default languages passed to Engine
	JobTimeout   time.Duration // default 90s (allows first-call Vision cold start)
	MaxRetries   int           // default 1
	RetryBackoff time.Duration // default 250ms
	OnResult     func(ctx context.Context, completed CompletedJob)
	OnDrop       func(job Job)
}

// Queue runs OCR asynchronously off the screen capture & encoding hot path.
// Submissions are non-blocking so recording never stalls when OCR falls behind.
type Queue struct {
	engine       Engine
	workers      int
	languages    []string
	jobTimeout   time.Duration
	maxRetries   int
	retryBackoff time.Duration
	onResult     func(ctx context.Context, completed CompletedJob)
	onDrop       func(job Job)

	jobs   chan Job
	mu     sync.RWMutex
	closed bool
	wg     sync.WaitGroup

	enqueued      atomic.Int64
	processed     atomic.Int64
	failed        atomic.Int64
	dropped       atomic.Int64
	lastLatencyMS atomic.Int64
}

// NewQueue constructs and starts the asynchronous OCR worker pool.
func NewQueue(opts QueueOptions) *Queue {
	workers := opts.Workers
	if workers <= 0 {
		workers = 1
	}
	queueSize := opts.QueueSize
	if queueSize <= 0 {
		queueSize = 8
	}
	timeout := opts.JobTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	backoff := opts.RetryBackoff
	if backoff <= 0 {
		backoff = 250 * time.Millisecond
	}
	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	langs := make([]string, len(opts.Languages))
	copy(langs, opts.Languages)

	q := &Queue{
		engine:       opts.Engine,
		workers:      workers,
		languages:    langs,
		jobTimeout:   timeout,
		maxRetries:   maxRetries,
		retryBackoff: backoff,
		onResult:     opts.OnResult,
		onDrop:       opts.OnDrop,
		jobs:         make(chan Job, queueSize),
	}
	for i := 0; i < workers; i++ {
		q.wg.Add(1)
		go q.worker()
	}
	return q
}

// Submit attempts to enqueue a job without blocking the caller.
// Returns false if the queue is full or closed.
func (q *Queue) Submit(job Job) bool {
	if q == nil || job.Image == nil {
		return false
	}
	if len(job.Languages) == 0 && len(q.languages) > 0 {
		job.Languages = q.languages
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.closed {
		return false
	}
	select {
	case q.jobs <- job:
		q.enqueued.Add(1)
		return true
	default:
		q.dropped.Add(1)
		if q.onDrop != nil {
			q.onDrop(job)
		}
		return false
	}
}

// Stats returns a snapshot of queue counters.
func (q *Queue) Stats() QueueStats {
	if q == nil {
		return QueueStats{}
	}
	engName := ""
	if q.engine != nil {
		engName = q.engine.Name()
	}
	return QueueStats{
		Engine:        engName,
		QueueDepth:    len(q.jobs),
		Enqueued:      q.enqueued.Load(),
		Processed:     q.processed.Load(),
		Failed:        q.failed.Load(),
		Dropped:       q.dropped.Load(),
		LastLatencyMS: q.lastLatencyMS.Load(),
	}
}

// Close stops accepting new jobs, waits for workers to drain queued items
// until ctx expires, and closes the underlying OCR engine.
func (q *Queue) Close(ctx context.Context) error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil
	}
	q.closed = true
	close(q.jobs)
	q.mu.Unlock()

	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("ocr queue drain timed out with %d jobs remaining", len(q.jobs))
	}
	if q.engine != nil {
		return q.engine.Close()
	}
	return nil
}

func (q *Queue) worker() {
	defer q.wg.Done()
	for job := range q.jobs {
		completed := q.runJob(job)
		// Clear image reference promptly so GC can reclaim large raw bitmaps.
		completed.Job.Image = nil
		if completed.Err != nil {
			q.failed.Add(1)
		} else {
			q.processed.Add(1)
			q.lastLatencyMS.Store(completed.Result.LatencyMS)
		}
		if q.onResult != nil {
			q.onResult(context.Background(), completed)
		}
	}
}

func (q *Queue) runJob(job Job) CompletedJob {
	var lastRes Result
	var lastErr error
	attempts := q.maxRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(q.retryBackoff * time.Duration(attempt))
		}
		ctx, cancel := context.WithTimeout(context.Background(), q.jobTimeout)
		var res Result
		var err error
		if cloud, ok := q.engine.(*CloudRelayEngine); ok {
			res, err = cloud.RecognizeFrame(ctx, job.FrameID, job.CapturedAt, job.AppName, job.WindowTitle, job.Image, job.Languages)
		} else {
			res, err = q.engine.Recognize(ctx, job.Image, job.Languages)
		}
		cancel()
		lastRes = res
		lastErr = err
		if err == nil {
			return CompletedJob{Job: job, Result: res}
		}
	}
	return CompletedJob{Job: job, Result: lastRes, Err: lastErr}
}
