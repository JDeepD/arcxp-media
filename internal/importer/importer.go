package importer

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jdeepd/arcxp-media/internal/store"
)

// Runner executes a single `vip import media` invocation.
type Runner interface {
	Run(ctx context.Context, bin string, args []string, logWriter io.Writer) error
}

// ExecRunner invokes the real `vip` CLI binary.
type ExecRunner struct {
	// GracePeriod is how long to wait after sending SIGINT before escalating to SIGKILL
	// on context cancellation (defaults to 15s).
	GracePeriod time.Duration
}

// Run executes bin with args and streams combined stdout/stderr into logWriter.
// On context cancellation it sends SIGINT first and waits up to GracePeriod before SIGKILL.
func (r ExecRunner) Run(ctx context.Context, bin string, args []string, logWriter io.Writer) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	grace := r.GracePeriod
	if grace <= 0 {
		grace = 15 * time.Second
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = grace
	return cmd.Run()
}

// Options configures sequential VIP media imports.
type Options struct {
	VIPApp              string // e.g. "my-app.production" (without leading @)
	VIPBin              string // default "vip"
	URLBase             string // optional public HTTPS base URL serving chunks; empty = pass local file path
	LogsDir             string
	BlogIDs             []int
	ChunkName           string
	Force               bool // pass --force to skip VIP CLI confirmation prompt
	Overwrite           bool
	SaveErrorLog        bool
	ExportErrorsJSON    bool
	ExtraArgs           []string
	MaxRetries          int
	RetryDelay          time.Duration
	ImportDelay         time.Duration
	RetryFailed         bool
	ContinueOnError     bool
	DeleteAfterImport   bool
	DryRun              bool
	SkipLock            bool // caller already holds import.lock
	SkipCompletionCheck bool // disable requiring Status: COMPLETED in VIP output
	Runner              Runner
	LogFn               func(format string, args ...any)
}

// Summary reports outcomes of an import run.
type Summary struct {
	ChunksTargeted int
	ChunksImported int
	ChunksFailed   int
	ChunksDeleted  int
	FilesFailed    int
}

// Run sequentially imports packed zip chunks into WordPress VIP under an exclusive flock.
func Run(ctx context.Context, st *store.Store, opts Options) (Summary, error) {
	var sum Summary

	app := strings.TrimPrefix(strings.TrimSpace(opts.VIPApp), "@")
	if app == "" {
		return sum, fmt.Errorf("--app (or ARCXP_MEDIA_VIP_APP) is required, e.g. my-app.production")
	}
	if opts.VIPBin == "" {
		opts.VIPBin = "vip"
	}
	if opts.LogsDir == "" {
		opts.LogsDir = "logs"
	}
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = 60 * time.Second
	}
	if opts.Runner == nil {
		opts.Runner = ExecRunner{}
	}
	if opts.LogFn == nil {
		opts.LogFn = func(string, ...any) {}
	}

	if err := os.MkdirAll(opts.LogsDir, 0o755); err != nil {
		return sum, fmt.Errorf("create logs dir %q: %w", opts.LogsDir, err)
	}

	if !opts.DryRun && !opts.SkipLock {
		lockPath := filepath.Join(opts.LogsDir, "import.lock")
		lock, err := AcquireLock(lockPath)
		if err != nil {
			return sum, err
		}
		defer lock.Release()
	}

	chunks, err := st.ListChunksForImport(opts.BlogIDs, opts.ChunkName, opts.RetryFailed)
	if err != nil {
		return sum, err
	}
	sum.ChunksTargeted = len(chunks)
	if len(chunks) == 0 {
		return sum, nil
	}

	var firstChunkErr error
	for idx, ch := range chunks {
		if err := ctx.Err(); err != nil {
			return sum, err
		}

		sourceArg := ch.FilePath
		if opts.URLBase != "" {
			sourceArg = strings.TrimRight(opts.URLBase, "/") + "/" + ch.ChunkName
		} else if !opts.DryRun {
			if _, err := os.Stat(ch.FilePath); err != nil {
				msg := fmt.Sprintf("chunk file missing on disk: %s", ch.FilePath)
				_ = st.UpdateChunkStatus(ch.ChunkName, store.ChunkFailed, false, msg, "")
				sum.ChunksFailed++
				chunkErr := fmt.Errorf("%s", msg)
				if !opts.ContinueOnError {
					return sum, chunkErr
				}
				if firstChunkErr == nil {
					firstChunkErr = chunkErr
				}
				opts.LogFn("continuing after missing chunk %s: %v", ch.ChunkName, chunkErr)
				continue
			}
		}

		args := buildVIPArgs(app, sourceArg, opts)
		if opts.DryRun {
			opts.LogFn("[dry-run] %s %s", opts.VIPBin, strings.Join(args, " "))
			continue
		}

		var lastErr error
		var lastLogPath string
		succeeded := false
		attemptsUsed := 0
		partialFailures := 0
		var partialWarning string

		for attempt := 1; attempt <= opts.MaxRetries; attempt++ {
			if err := ctx.Err(); err != nil {
				return sum, err
			}
			attemptsUsed = attempt

			ts := time.Now().UTC().Format("20060102-150405")
			logPath := filepath.Join(opts.LogsDir, fmt.Sprintf("import_%s_a%d_%s.log", strings.TrimSuffix(ch.ChunkName, ".zip"), attempt, ts))
			lastLogPath = logPath

			if err := st.UpdateChunkStatus(ch.ChunkName, store.ChunkImporting, true, "", logPath); err != nil {
				return sum, fmt.Errorf("mark chunk importing: %w", err)
			}

			opts.LogFn("[%d/%d] importing %s (attempt %d/%d, %d files) -> %s",
				idx+1, len(chunks), ch.ChunkName, attempt, opts.MaxRetries, ch.FileCount, logPath)

			logFile, err := os.Create(logPath)
			if err != nil {
				return sum, fmt.Errorf("create import log %q: %w", logPath, err)
			}
			_, _ = fmt.Fprintf(logFile, "# cmd: %s %s\n# started: %s\n\n", opts.VIPBin, strings.Join(args, " "), time.Now().UTC().Format(time.RFC3339))

			runErr := opts.Runner.Run(ctx, opts.VIPBin, args, logFile)
			_ = logFile.Close()

			if runErr == nil {
				rep, inspectErr := inspectImportLog(logPath)
				if inspectErr != nil {
					lastErr = fmt.Errorf("inspect vip import log: %w", inspectErr)
					opts.LogFn("chunk %s attempt %d failed: %v", ch.ChunkName, attempt, lastErr)
					break
				}
				if !opts.SkipCompletionCheck && !rep.isCompleted() {
					if rep.FinalStatus != "" {
						lastErr = fmt.Errorf("vip import exited 0 without completing (status: %s; see %s)", rep.FinalStatus, logPath)
					} else {
						lastErr = fmt.Errorf("vip import exited 0 without 'Status: COMPLETED' (prompt declined or VIP API error; see %s)", logPath)
					}
					opts.LogFn("chunk %s attempt %d failed: %v", ch.ChunkName, attempt, lastErr)
					if attempt < opts.MaxRetries {
						if err := sleepCtx(ctx, opts.RetryDelay); err != nil {
							_ = st.UpdateChunkStatus(ch.ChunkName, store.ChunkFailed, false, lastErr.Error(), lastLogPath)
							return sum, err
						}
					}
					continue
				}
				if !rep.hasErrors() {
					succeeded = true
					break
				}

				// Account for per-file VIP import errors so export-backfill never clears
				// stubs for files that failed to upload. If we cannot account for every
				// failed file, fail closed immediately without re-uploading the zip.
				if !rep.HasUnknownErrors && len(rep.FailedDestRels) > 0 {
					matched, _, committed, markErr := st.MarkChunkPlacementsImportFailed(ch.ChunkName, rep.FailedDestRels, rep.ReportedFailures, true)
					if markErr != nil {
						lastErr = fmt.Errorf("record failed placements: %w", markErr)
						opts.LogFn("chunk %s attempt %d failed: %v", ch.ChunkName, attempt, lastErr)
						break
					}
					if committed {
						partialFailures = matched
						errRef := logPath
						if len(rep.ErrorFiles) > 0 {
							errRef = fmt.Sprintf("%s; error file: %s", logPath, strings.Join(rep.ErrorFiles, ", "))
						}
						partialWarning = fmt.Sprintf("imported with %d file error(s) marked SKIPPED:vip-import-error (see %s)", matched, errRef)
						succeeded = true
						break
					}
					lastErr = fmt.Errorf("vip reported %d file error(s) (%d parsed, %d matched in chunk); failing closed to protect stubs (see %s)",
						rep.ReportedFailures, len(rep.FailedDestRels), matched, logPath)
				} else {
					lastErr = fmt.Errorf("vip reported per-file import errors (%d failed) without identifiable file paths; failing closed to protect stubs (see %s)",
						rep.ReportedFailures, logPath)
				}
				opts.LogFn("chunk %s attempt %d failed: %v", ch.ChunkName, attempt, lastErr)
				break
			}
			lastErr = runErr
			opts.LogFn("chunk %s attempt %d failed: %v", ch.ChunkName, attempt, runErr)

			if attempt < opts.MaxRetries {
				if err := sleepCtx(ctx, opts.RetryDelay); err != nil {
					_ = st.UpdateChunkStatus(ch.ChunkName, store.ChunkFailed, false, lastErr.Error(), lastLogPath)
					return sum, err
				}
			}
		}

		if !succeeded {
			errMsg := "vip import failed"
			if lastErr != nil {
				errMsg = lastErr.Error()
			}
			_ = st.UpdateChunkStatus(ch.ChunkName, store.ChunkFailed, false, errMsg, lastLogPath)
			sum.ChunksFailed++
			chunkErr := fmt.Errorf("chunk %s failed after %d attempt(s): %v (see %s)", ch.ChunkName, attemptsUsed, lastErr, lastLogPath)
			if !opts.ContinueOnError {
				return sum, chunkErr
			}
			if firstChunkErr == nil {
				firstChunkErr = chunkErr
			}
			opts.LogFn("continuing after failed chunk %s", ch.ChunkName)
			continue
		}

		if err := st.UpdateChunkStatus(ch.ChunkName, store.ChunkImported, false, partialWarning, lastLogPath); err != nil {
			return sum, fmt.Errorf("mark chunk imported: %w", err)
		}
		sum.ChunksImported++
		sum.FilesFailed += partialFailures
		if partialFailures > 0 {
			opts.LogFn("imported %s with %d per-file error(s) excluded from backfill (keeping local archive)", ch.ChunkName, partialFailures)
		} else {
			opts.LogFn("imported %s successfully", ch.ChunkName)
		}

		if opts.DeleteAfterImport && partialFailures == 0 && ch.FilePath != "" {
			if err := os.Remove(ch.FilePath); err == nil {
				_ = st.UpdateChunkStatus(ch.ChunkName, store.ChunkDeleted, false, "", lastLogPath)
				sum.ChunksDeleted++
				opts.LogFn("deleted local archive %s", ch.FilePath)
			}
		}

		// Pause between chunks (VIP media import cooldown).
		if idx < len(chunks)-1 && opts.ImportDelay > 0 {
			if err := sleepCtx(ctx, opts.ImportDelay); err != nil {
				return sum, err
			}
		}
	}

	if firstChunkErr != nil {
		return sum, fmt.Errorf("%d chunk(s) failed import (first error: %w)", sum.ChunksFailed, firstChunkErr)
	}
	return sum, nil
}

func buildVIPArgs(app, sourceArg string, opts Options) []string {
	args := []string{"@" + app, "import", "media", sourceArg}
	if opts.Force {
		args = append(args, "--force")
	}
	if opts.Overwrite {
		args = append(args, "--overwriteExistingFiles")
	}
	if opts.SaveErrorLog {
		args = append(args, "--saveErrorLog")
	}
	if opts.ExportErrorsJSON {
		args = append(args, "--exportFileErrorsToJson")
	}
	args = append(args, opts.ExtraArgs...)
	return args
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
