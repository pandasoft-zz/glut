package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pandasoft-zz/glut/internal/config"
)

func TestRunIsolatesEnvironmentAndCapturesJobs(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	mockDir := filepath.Join(tempDir, "mock-bin")
	if err := os.MkdirAll(mockDir, 0755); err != nil {
		t.Fatalf("create mock dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", runScript(mockDir)); err != nil {
		t.Fatalf("write mock gitlab-ci-local: %v", err)
	}

	cfg := ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: echo hi\n",
		EnvVars: map[string]string{
			"CI_JOB_NAME": "build",
		},
		MockBinPath: mockDir,
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
			"HOST_SECRET=should-not-leak",
			config.EnvMockLogDir + "=" + filepath.Join(tempDir, "mock-logs"),
			config.EnvMockBinReal + "=" + filepath.Join(tempDir, "mock-real"),
		},
	}

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	job, ok := result.Jobs["build"]
	if !ok {
		t.Fatalf("expected build job, got %#v", result.Jobs)
	}
	if job.ExitStatus != 0 {
		t.Fatalf("job exit = %d, want 0", job.ExitStatus)
	}
	if job.Stdout != "job ok" {
		t.Fatalf("job stdout = %q, want %q", job.Stdout, "job ok")
	}
	if job.Stderr != "warn" {
		t.Fatalf("job stderr = %q, want %q", job.Stderr, "warn")
	}
	if strings.Contains(result.RawStdout, "HOST_SECRET_PRESENT=yes") {
		t.Fatal("expected host env var to stay hidden")
	}
	if !strings.Contains(result.RawStdout, "FIRST_PATH="+mockDir) {
		t.Fatalf("expected mock path first, got stdout %q", result.RawStdout)
	}

	pipelineData, err := os.ReadFile(filepath.Join(tempDir, pipelineFileName))
	if err != nil {
		t.Fatalf("read pipeline file: %v", err)
	}
	if string(pipelineData) != cfg.PipelineYAML {
		t.Fatalf("pipeline file = %q, want %q", string(pipelineData), cfg.PipelineYAML)
	}
}

func TestRunTimeoutReturnsClearError(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", sleepScript()); err != nil {
		t.Fatalf("write timeout script: %v", err)
	}

	_, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: sleep 1\n",
		Timeout:       50 * time.Millisecond,
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "test timeout after 50ms") {
		t.Fatalf("timeout error = %q", err)
	}
}

func TestRunTimeoutKillsGrandchildHoldingPipe(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("process-group semantics differ on windows")
	}
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", grandchildPipeHolderScript()); err != nil {
		t.Fatalf("write timeout script: %v", err)
	}

	start := time.Now()
	_, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: sleep 30\n",
		Timeout:       50 * time.Millisecond,
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "test timeout after 50ms") {
		t.Fatalf("timeout error = %q", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("Run took %s, want it bounded well under the grandchild's sleep — timeout is not killing the process tree", elapsed)
	}
}

func TestRunTreatsCancellationAsInterruptedEvenWithJobOutput(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", jobThenSleepScript()); err != nil {
		t.Fatalf("write script: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	result, err := Run(ctx, ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: echo hi\n",
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err == nil {
		t.Fatal("expected an error on cancellation, even though job output was captured")
	}
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("err = %v, want ErrInterrupted", err)
	}
	if len(result.Jobs) == 0 {
		t.Fatal("expected the test setup to have captured job output before cancellation")
	}
}

func TestRunAllowsFailedPipelineWhenJobOutputWasCaptured(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", failedJobScript()); err != nil {
		t.Fatalf("write failing gitlab-ci-local: %v", err)
	}

	result, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "failing-job:\n  script: exit 7\n",
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v, want nil for captured job failure", err)
	}
	job := result.Jobs["failing-job"]
	if job.ExitStatus != 7 || job.Stderr != "denied" {
		t.Fatalf("job = %#v", job)
	}
}

func TestRunReturnsCommandErrorWhenNoJobWasCaptured(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", badArgsScript()); err != nil {
		t.Fatalf("write bad gitlab-ci-local: %v", err)
	}

	_, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: echo hi\n",
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err == nil {
		t.Fatal("Run() error = nil, want command error")
	}
	if !strings.Contains(err.Error(), "Unknown arguments") {
		t.Fatalf("Run() error = %v, want command output", err)
	}
}

// TestRunFailsLoudWhenNoJobStatusLinesMatch guards against a gitlab-ci-local
// output-format change turning into false PASSes: when job output lines parse
// but no status line does, every ExitStatus would silently default to 0.
// Run must fail with a version diagnostic instead.
func TestRunFailsLoudWhenNoJobStatusLinesMatch(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", outputWithoutStatusScript()); err != nil {
		t.Fatalf("write gitlab-ci-local: %v", err)
	}

	result, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: echo hi\n",
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err == nil {
		t.Fatalf("Run() error = nil, want a loud parse failure; jobs = %#v", result.Jobs)
	}
	if !strings.Contains(err.Error(), "no job status lines matched") {
		t.Fatalf("Run() error = %v, want a status-parse diagnostic", err)
	}
	if !strings.Contains(err.Error(), "GLUT is tested with") {
		t.Fatalf("Run() error = %v, want the tested gitlab-ci-local version in the message", err)
	}
	if len(result.Jobs) == 0 {
		t.Fatal("result.Jobs is empty; the guard must only fire when job output was captured")
	}
}

// TestRunFailedPipelineWithoutParsedStatusReturnsError pins the tightened
// error path: a non-zero gitlab-ci-local exit is only treated as "a job
// failed on its own merits" when at least one job status was actually parsed.
// Output lines alone must surface the command error instead.
func TestRunFailedPipelineWithoutParsedStatusReturnsError(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", outputWithoutStatusFailingScript()); err != nil {
		t.Fatalf("write gitlab-ci-local: %v", err)
	}

	_, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: echo hi\n",
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err == nil {
		t.Fatal("Run() error = nil, want the command error when no job status was parsed")
	}
	if !strings.Contains(err.Error(), "run gitlab-ci-local") {
		t.Fatalf("Run() error = %v, want the wrapped command error", err)
	}
}

func TestListJobsParsesNames(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", listScript()); err != nil {
		t.Fatalf("write list script: %v", err)
	}

	jobs, err := ListJobs(context.Background(), ExecutorConfig{
		WorkspacePath: tempDir,
		PipelineYAML:  "job:\n  script: echo hi\n",
		HostEnv: []string{
			"PATH=" + joinPath(binDir, hostPath),
			"HOME=" + tempDir,
			"TMP=" + tempDir,
		},
	})
	if err != nil {
		t.Fatalf("ListJobs() error = %v", err)
	}

	want := []JobListEntry{{Name: "build", When: "on_success"}, {Name: "test", When: "manual"}}
	if !reflect.DeepEqual(jobs, want) {
		t.Fatalf("ListJobs() = %#v, want %#v", jobs, want)
	}
}

func TestListJobsReportsCommandAndTimeoutErrors(t *testing.T) {
	t.Parallel()
	hostPath := os.Getenv("PATH")

	t.Run("command error", func(t *testing.T) {
		t.Parallel()
		tempDir := t.TempDir()
		binDir := filepath.Join(tempDir, "bin")
		if err := os.MkdirAll(binDir, 0755); err != nil {
			t.Fatalf("create bin dir: %v", err)
		}
		if err := writeExecutable(binDir, "gitlab-ci-local", badArgsScript()); err != nil {
			t.Fatalf("write bad gitlab-ci-local: %v", err)
		}

		_, err := ListJobs(context.Background(), ExecutorConfig{
			WorkspacePath: tempDir,
			PipelineYAML:  "job:\n  script: echo hi\n",
			HostEnv: []string{
				"PATH=" + joinPath(binDir, hostPath),
				"HOME=" + tempDir,
				"TMP=" + tempDir,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "list gitlab-ci-local jobs") {
			t.Fatalf("ListJobs() error = %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		tempDir := t.TempDir()
		binDir := filepath.Join(tempDir, "bin")
		if err := os.MkdirAll(binDir, 0755); err != nil {
			t.Fatalf("create bin dir: %v", err)
		}
		if err := writeExecutable(binDir, "gitlab-ci-local", sleepScript()); err != nil {
			t.Fatalf("write timeout script: %v", err)
		}

		_, err := ListJobs(context.Background(), ExecutorConfig{
			WorkspacePath: tempDir,
			PipelineYAML:  "job:\n  script: echo hi\n",
			Timeout:       50 * time.Millisecond,
			HostEnv: []string{
				"PATH=" + joinPath(binDir, hostPath),
				"HOME=" + tempDir,
				"TMP=" + tempDir,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "test timeout after 50ms") {
			t.Fatalf("ListJobs() error = %v", err)
		}
	})
}

// TestGitLabCILocalDockerModeAddsVolumeAndExtraHost verifies BUG-2 and BUG-4: when
// UseDocker is true the executor must pass --volume (so mock binaries and the git
// origin inside work.Dir are reachable from inside Docker containers) and --extra-host
// (glut-mock and host.docker.internal aliases pointing to the GLUT bridge IP).
func TestGitLabCILocalDockerModeAddsVolumeAndExtraHost(t *testing.T) {
	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	if err := writeExecutable(binDir, "gitlab-ci-local", echoArgsScript()); err != nil {
		t.Fatalf("write echo-args script: %v", err)
	}

	t.Setenv("PATH", joinPath(binDir, hostPath))
	t.Setenv("HOME", tempDir)
	t.Setenv("TMP", tempDir)

	volumeMount := tempDir + ":" + tempDir
	extraHost := "host.docker.internal:host-gateway"

	result, err := Run(context.Background(), ExecutorConfig{
		WorkspacePath:    tempDir,
		PipelineYAML:     "job:\n  image: alpine\n  script: echo hi\n",
		UseDocker:        true,
		DockerVolumes:    []string{volumeMount},
		DockerExtraHosts: []string{extraHost},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if !strings.Contains(result.RawStdout, "--volume") {
		t.Errorf("--volume missing from gitlab-ci-local args; stdout = %q", result.RawStdout)
	}
	if !strings.Contains(result.RawStdout, volumeMount) {
		t.Errorf("volume mount %q missing from args; stdout = %q", volumeMount, result.RawStdout)
	}
	if !strings.Contains(result.RawStdout, "--extra-host") {
		t.Errorf("--extra-host missing from gitlab-ci-local args; stdout = %q", result.RawStdout)
	}
	if !strings.Contains(result.RawStdout, extraHost) {
		t.Errorf("extra host %q missing from args; stdout = %q", extraHost, result.RawStdout)
	}
	if strings.Contains(result.RawStdout, "--shell-executor-no-image") {
		t.Errorf("--shell-executor-no-image must not appear in docker mode; stdout = %q", result.RawStdout)
	}
}

// TestRunMonitorsDockerOutputOnlyWhenVolumeStrategyConfigured verifies the
// output monitor is gated on cfg.MonitorVolume, not on cfg.DockerVolumes.
// Before the fix, a non-empty DockerVolumes (e.g. a bind-mount host-path
// pair, which can never match a real Docker volume) started a `docker
// events` watcher that ran for the whole pipeline capturing nothing.
func TestRunMonitorsDockerOutputOnlyWhenVolumeStrategyConfigured(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("docker events monitor is not exercised on windows")
	}

	hostPath := os.Getenv("PATH")
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}
	// Sleep briefly before exiting so the monitor's goroutine has time to
	// actually start "docker events" before Run() reaches monitor.stop() —
	// otherwise the two race and the process can be killed before it runs.
	if err := writeExecutable(binDir, "gitlab-ci-local", "#!/bin/sh\nsleep 0.3\necho \"$@\"\n"); err != nil {
		t.Fatalf("write echo-args script: %v", err)
	}

	callLog := filepath.Join(tempDir, "docker-calls.log")
	dockerScript := "#!/bin/sh\n" +
		"echo \"$@\" >> '" + callLog + "'\n" +
		"if [ \"$1\" = \"events\" ]; then sleep 5; fi\n"
	if err := writeExecutable(binDir, "docker", dockerScript); err != nil {
		t.Fatalf("write mock docker: %v", err)
	}

	t.Setenv("PATH", joinPath(binDir, hostPath))
	t.Setenv("HOME", tempDir)
	t.Setenv("TMP", tempDir)

	runOnce := func(monitorVolume string) string {
		if err := os.RemoveAll(callLog); err != nil {
			t.Fatalf("reset call log: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := Run(ctx, ExecutorConfig{
			WorkspacePath: tempDir,
			PipelineYAML:  "job:\n  image: alpine\n  script: echo hi\n",
			UseDocker:     true,
			DockerVolumes: []string{tempDir + ":" + tempDir}, // bind-mount shape
			MonitorVolume: monitorVolume,
		}); err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		data, err := os.ReadFile(callLog)
		if err != nil {
			if os.IsNotExist(err) {
				return ""
			}
			t.Fatalf("read call log: %v", err)
		}
		return string(data)
	}

	if calls := runOnce(""); strings.Contains(calls, "events") {
		t.Fatalf("bind-mount workspace (empty MonitorVolume) should not start `docker events`; calls = %q", calls)
	}

	if calls := runOnce("glut-test-volume"); !strings.Contains(calls, "events") {
		t.Fatalf("named-volume workspace (MonitorVolume set) should start `docker events`; calls = %q", calls)
	}
}

func TestGitLabCILocalArgumentsMatchVendoredVersion(t *testing.T) {
	t.Parallel()
	args := append(baseArgs(ExecutorConfig{}), envArgs(map[string]string{"CI": "true"})...)
	joined := strings.Join(args, " ")

	if !strings.Contains(joined, "--shell-executor-no-image") {
		t.Fatalf("args = %q, want shell executor flag", joined)
	}
	if strings.Contains(joined, "--force-shell-executor") {
		t.Fatalf("args = %q, must not use force-shell flag for default mode", joined)
	}
	if !strings.Contains(joined, "--variable CI=true") {
		t.Fatalf("args = %q, want --variable", joined)
	}
	if strings.Contains(joined, "--env") {
		t.Fatalf("args = %q, must not use unsupported --env", joined)
	}
}

func TestGitLabCILocalForceShellUsesForceShellExecutor(t *testing.T) {
	args := baseArgs(ExecutorConfig{ForceShell: true})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--force-shell-executor") {
		t.Fatalf("args = %q, want --force-shell-executor", joined)
	}
	if strings.Contains(joined, "--shell-executor-no-image") {
		t.Fatalf("args = %q, --shell-executor-no-image must not appear alongside --force-shell-executor", joined)
	}
}

func TestGitLabCILocalDockerModeHasNoShellFlag(t *testing.T) {
	args := baseArgs(ExecutorConfig{UseDocker: true})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--force-shell-executor") {
		t.Fatalf("args = %q, docker mode must not use force-shell", joined)
	}
	if strings.Contains(joined, "--shell-executor-no-image") {
		t.Fatalf("args = %q, docker mode must not use shell-executor-no-image", joined)
	}
}

func TestParseJobOutputsFromGitLabCILocalLogs(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		"build:image starting shell (test)",
		"build:image $ echo ok",
		"build:image > ok",
		"",
		" PASS  build:image",
		"release:publish starting shell (deploy)",
		"release:publish $ exit 7",
		"",
		" FAIL  release:publish",
		"  > $ exit 7",
	}, "\n")
	stderr := strings.Join([]string{
		"release:publish > denied",
		"release:publish finished in 19 ms  FAIL 7 ",
	}, "\n")

	jobs := parseJobOutputs(stdout, stderr)
	if jobs["build:image"].ExitStatus != 0 || jobs["build:image"].Stdout != "ok" {
		t.Fatalf("build job = %#v", jobs["build:image"])
	}
	if jobs["release:publish"].ExitStatus != 7 || jobs["release:publish"].Stderr != "denied" {
		t.Fatalf("release job = %#v", jobs["release:publish"])
	}
}

func TestParseJobOutputsHandlesAllowFailureWarnStatus(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		"check-fail starting shell (test)",
		"check-fail $ exit 2",
		"check-fail finished in 15 ms  WARN 2 ",
		"",
		" WARN  check-fail  pre_script",
		"  > $ exit 2",
	}, "\n")

	jobs := parseJobOutputs(stdout, "")
	job, ok := jobs["check-fail"]
	if !ok {
		t.Fatalf("expected check-fail job to be present, got %#v", jobs)
	}
	if job.ExitStatus != 2 {
		t.Fatalf("exit status = %d, want 2", job.ExitStatus)
	}
}

func TestParseJobOutputsHandlesMultilineAndMissingFailCode(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		"test-job > first",
		"test-job > second",
		" FAIL  test-job",
	}, "\n")

	jobs := parseJobOutputs(stdout, "")
	job := jobs["test-job"]
	if job.ExitStatus != 1 {
		t.Fatalf("exit status = %d, want 1", job.ExitStatus)
	}
	if job.Stdout != "first\nsecond" {
		t.Fatalf("stdout = %q", job.Stdout)
	}
}

func TestParseJobListJSON(t *testing.T) {
	t.Parallel()

	t.Run("parses names and when, filters never", func(t *testing.T) {
		t.Parallel()
		stdout := `[
			{"name": "build", "when": "on_success"},
			{"name": "deploy", "when": "manual"},
			{"name": "skip", "when": "never"}
		]`
		jobs, err := parseJobListJSON(stdout, "Using fallback git data\n")
		if err != nil {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
		want := []JobListEntry{{Name: "build", When: "on_success"}, {Name: "deploy", When: "manual"}}
		if !reflect.DeepEqual(jobs, want) {
			t.Fatalf("jobs = %#v, want %#v", jobs, want)
		}
	})

	t.Run("skips diagnostics before the JSON array", func(t *testing.T) {
		t.Parallel()
		jobs, err := parseJobListJSON("parsing finished in 43 ms.\n[{\"name\": \"build\", \"when\": \"always\"}]", "")
		if err != nil {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
		want := []JobListEntry{{Name: "build", When: "always"}}
		if !reflect.DeepEqual(jobs, want) {
			t.Fatalf("jobs = %#v, want %#v", jobs, want)
		}
	})

	t.Run("tolerates a diagnostic line after the JSON array", func(t *testing.T) {
		t.Parallel()
		// json.Unmarshal rejects trailing bytes after the array; a Decoder
		// must still parse it, since gitlab-ci-local can print a diagnostic
		// line right after the job list.
		stdout := `[{"name": "build", "when": "always"}]` + "\nparsing finished in 43 ms.\n"
		jobs, err := parseJobListJSON(stdout, "")
		if err != nil {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
		want := []JobListEntry{{Name: "build", When: "always"}}
		if !reflect.DeepEqual(jobs, want) {
			t.Fatalf("jobs = %#v, want %#v", jobs, want)
		}
	})

	t.Run("skips warnings containing brackets", func(t *testing.T) {
		t.Parallel()
		stdout := "WARN Avoid overriding predefined variables [CI_COMMIT_BRANCH,CI_PIPELINE_SOURCE] as it can cause...\n" +
			`[{"name": "build", "when": "manual"}]`
		jobs, err := parseJobListJSON(stdout, "")
		if err != nil {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
		want := []JobListEntry{{Name: "build", When: "manual"}}
		if !reflect.DeepEqual(jobs, want) {
			t.Fatalf("jobs = %#v, want %#v", jobs, want)
		}
	})

	t.Run("deduplicates names", func(t *testing.T) {
		t.Parallel()
		jobs, err := parseJobListJSON(`[{"name": "build", "when": "always"}, {"name": "build", "when": "always"}]`, "")
		if err != nil {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
		if len(jobs) != 1 {
			t.Fatalf("jobs = %#v, want one entry", jobs)
		}
	})

	t.Run("empty array", func(t *testing.T) {
		t.Parallel()
		jobs, err := parseJobListJSON("[]", "")
		if err != nil {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
		if len(jobs) != 0 {
			t.Fatalf("jobs = %#v, want empty", jobs)
		}
	})

	t.Run("malformed output reports stderr tail", func(t *testing.T) {
		t.Parallel()
		_, err := parseJobListJSON("name  stage  when\nbuild  test  always\n", "some tool warning\n")
		if err == nil {
			t.Fatal("parseJobListJSON() expected error for non-JSON output")
		}
		if !strings.Contains(err.Error(), "--list-json") || !strings.Contains(err.Error(), "some tool warning") {
			t.Fatalf("parseJobListJSON() error = %v", err)
		}
	})
}

func TestExecutorHelperErrorBranches(t *testing.T) {
	t.Parallel()
	if err := writePipeline(ExecutorConfig{}); err == nil {
		t.Fatal("writePipeline should require workspace path")
	}
	if err := writePipeline(ExecutorConfig{WorkspacePath: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("writePipeline should fail for missing workspace directory")
	}

	jobs := map[string]JobOutput{}
	parseJobMarkers(jobs, "not a marker\nGLUT_JOB|exit=0|stdout=missing name\n")
	if len(jobs) != 0 {
		t.Fatalf("parseJobMarkers should ignore invalid lines, got %#v", jobs)
	}
	if output, ok := parseJobMarker("GLUT_JOB|name=build|exit=bad|stdout=ok"); ok || output.Name != "" {
		t.Fatalf("parseJobMarker bad exit = %#v %v", output, ok)
	}
	if got := statusFromGitLab("FAIL", ""); got != 1 {
		t.Fatalf("statusFromGitLab missing code = %d", got)
	}
	if got := statusFromGitLab("PASS", "7"); got != 0 {
		t.Fatalf("statusFromGitLab pass = %d", got)
	}
	if got := firstLine("", "fallback"); got != "fallback" {
		t.Fatalf("firstLine fallback = %q", got)
	}
}

func TestCheckDependenciesReportsMissingCommands(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}

	for _, name := range []string{"gitlab-ci-local", "git", "bash"} {
		if err := writeExecutable(binDir, name, versionScript(name)); err != nil {
			t.Fatalf("write dependency script %s: %v", name, err)
		}
	}

	problems := CheckDependencies(context.Background(), []string{"PATH=" + binDir})
	if len(problems) != 1 {
		t.Fatalf("CheckDependencies() problems = %#v, want one optional rsync message", problems)
	}
	if !strings.Contains(problems[0], "rsync") {
		t.Fatalf("expected rsync warning, got %#v", problems)
	}
}

func TestCheckDependenciesReportsMissingRequiredCommand(t *testing.T) {
	t.Parallel()
	problems := CheckDependencies(context.Background(), []string{"PATH="})
	required := []string{"gitlab-ci-local", "git", "bash"}
	for _, name := range required {
		found := false
		for _, p := range problems {
			if strings.Contains(p, name) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected problem for required binary %q, got %#v", name, problems)
		}
	}
}

func TestCheckDependenciesReportsBrokenCommands(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}
	failScript := "#!/bin/sh\nexit 42\n"
	for _, name := range []string{"gitlab-ci-local", "git", "bash", "rsync"} {
		if err := writeExecutable(binDir, name, failScript); err != nil {
			t.Fatalf("write fail script %s: %v", name, err)
		}
	}
	problems := CheckDependencies(context.Background(), []string{"PATH=" + binDir})
	if len(problems) < 4 {
		t.Fatalf("CheckDependencies() problems = %#v, want problems for all 4 binaries", problems)
	}
	for _, name := range []string{"gitlab-ci-local", "git", "bash", "rsync"} {
		found := false
		for _, p := range problems {
			if strings.Contains(p, name) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected problem for binary %q, got %#v", name, problems)
		}
	}
}

func echoArgsScript() string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\necho %*\r\n"
	}
	return "#!/bin/sh\necho \"$@\"\n"
}

func writeExecutable(dir string, name string, content string) error {
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, name+".cmd")
		return os.WriteFile(path, []byte(content), 0755)
	}
	// Write via temp+rename to avoid ETXTBSY on overlayfs in Docker CI.
	tmp, err := os.CreateTemp(dir, ".tmp-exec-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0755); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, filepath.Join(dir, name))
}

func runScript(mockDir string) string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\n" +
			"if defined HOST_SECRET echo HOST_SECRET_PRESENT=yes\r\n" +
			"for /f \"tokens=1 delims=;\" %%A in (\"%PATH%\") do echo FIRST_PATH=%%A\r\n" +
			"echo GLUT_JOB^|name=build^|exit=0^|stdout=job ok^|stderr=warn\r\n"
	}
	return "#!/bin/sh\n" +
		"if [ -n \"$HOST_SECRET\" ]; then echo HOST_SECRET_PRESENT=yes; fi\n" +
		"echo FIRST_PATH=\"${PATH%%:*}\"\n" +
		"echo 'GLUT_JOB|name=build|exit=0|stdout=job ok|stderr=warn'\n"
}

func sleepScript() string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\nping 127.0.0.1 -n 3 >nul\r\n"
	}
	return "#!/bin/sh\nsleep 1\n"
}

// jobThenSleepScript emits a passing job marker before sleeping, so a run
// cancelled mid-sleep has non-empty result.Jobs by the time it is killed.
func jobThenSleepScript() string {
	return "#!/bin/sh\n" +
		"echo 'GLUT_JOB|name=job|exit=0|stdout=ok|stderr='\n" +
		"sleep 5\n"
}

// grandchildPipeHolderScript backgrounds a long-lived process that inherits
// the stdout/stderr pipe before the parent sleeps past the test timeout.
// Killing only the direct child (the historical behavior) leaves the
// backgrounded process holding the pipe open, so cmd.Wait would block for
// the full 30s instead of returning once the timeout fires.
func grandchildPipeHolderScript() string {
	return "#!/bin/sh\nsleep 30 &\nsleep 30\n"
}

func listScript() string {
	jobsJSON := `[{"name":"build","when":"on_success"},{"name":"test","when":"manual"},{"name":"skip","when":"never"}]`
	if runtime.GOOS == "windows" {
		return "@echo off\r\necho " + jobsJSON + "\r\n"
	}
	return "#!/bin/sh\necho '" + jobsJSON + "'\n"
}

func failedJobScript() string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\n" +
			"echo failing-job ^> denied 1>&2\r\n" +
			"echo failing-job finished in 19 ms  FAIL 7 1>&2\r\n" +
			"exit /b 1\r\n"
	}
	return "#!/bin/sh\n" +
		"echo 'failing-job > denied' >&2\n" +
		"echo 'failing-job finished in 19 ms  FAIL 7 ' >&2\n" +
		"exit 1\n"
}

func badArgsScript() string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\necho Unknown arguments: env 1>&2\r\nexit /b 1\r\n"
	}
	return "#!/bin/sh\necho 'Unknown arguments: env' >&2\nexit 1\n"
}

// outputWithoutStatusScript simulates a gitlab-ci-local whose job output lines
// still parse but whose status wording changed, so no finished/summary line
// matches — the false-PASS hazard the loud-failure guard exists for.
func outputWithoutStatusScript() string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\n" +
			"echo job ^> hello\r\n" +
			"echo job completed after 19 ms with status OK\r\n"
	}
	return "#!/bin/sh\n" +
		"echo 'job > hello'\n" +
		"echo 'job completed after 19 ms with status OK'\n"
}

// outputWithoutStatusFailingScript is the failing variant: output lines only,
// no parseable status, non-zero exit.
func outputWithoutStatusFailingScript() string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\n" +
			"echo job ^> hello\r\n" +
			"exit /b 1\r\n"
	}
	return "#!/bin/sh\n" +
		"echo 'job > hello'\n" +
		"exit 1\n"
}

func versionScript(name string) string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\necho " + name + " version\r\n"
	}
	return "#!/bin/sh\necho '" + name + " version'\n"
}

func joinPath(first string, rest string) string {
	if rest == "" {
		return first
	}
	return first + string(os.PathListSeparator) + rest
}

func TestBuildCommandEnvForwardsDockerVars(t *testing.T) {
	t.Parallel()

	t.Run("forwards docker vars when set", func(t *testing.T) {
		t.Parallel()
		cfg := ExecutorConfig{
			HostEnv: []string{
				"HOME=/home/runner",
				"PATH=/usr/bin",
				"DOCKER_HOST=tcp://docker:2375",
				"DOCKER_TLS_VERIFY=1",
				"DOCKER_CERT_PATH=/certs/client",
				"DOCKER_CONFIG=/home/runner/.docker",
				"SECRET=should-not-leak",
			},
		}
		result := envSliceToMap(buildCommandEnv(cfg))

		for _, key := range []string{"DOCKER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_CONFIG"} {
			if _, ok := result[key]; !ok {
				t.Errorf("expected %s to be forwarded, got env %v", key, result)
			}
		}
		if result["DOCKER_HOST"] != "tcp://docker:2375" {
			t.Errorf("DOCKER_HOST = %q, want tcp://docker:2375", result["DOCKER_HOST"])
		}
		if _, ok := result["SECRET"]; ok {
			t.Error("expected SECRET to be isolated, but it leaked into subprocess env")
		}
	})

	t.Run("does not set docker vars when absent from host env", func(t *testing.T) {
		t.Parallel()
		cfg := ExecutorConfig{
			HostEnv: []string{
				"HOME=/home/runner",
				"PATH=/usr/bin",
			},
		}
		result := envSliceToMap(buildCommandEnv(cfg))

		for _, key := range []string{"DOCKER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
			if v, ok := result[key]; ok {
				t.Errorf("expected %s to be absent when not in host env, got %q", key, v)
			}
		}
	})
}

func TestDockerArgsPrivilegedFlag(t *testing.T) {
	t.Parallel()
	t.Run("includes_privileged_when_true", func(t *testing.T) {
		t.Parallel()
		args := dockerArgs(ExecutorConfig{UseDocker: true, Privileged: true})
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--privileged") {
			t.Fatalf("args = %q, want --privileged", joined)
		}
	})
	t.Run("omits_privileged_when_false", func(t *testing.T) {
		t.Parallel()
		args := dockerArgs(ExecutorConfig{UseDocker: true, Privileged: false})
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--privileged") {
			t.Fatalf("args = %q, --privileged must be absent when Privileged=false", joined)
		}
	})
}

func TestBaseArgsDockerMode(t *testing.T) {
	t.Parallel()
	args := baseArgs(ExecutorConfig{UseDocker: true})
	for _, a := range args {
		if a == "--shell-executor-no-image" {
			t.Error("docker mode should not include --shell-executor-no-image")
		}
	}
	if len(args) == 0 {
		t.Error("expected non-empty args in docker mode")
	}
}

func TestEnvArgsSkipsGCLConfigKeys(t *testing.T) {
	t.Parallel()

	args := envArgs(map[string]string{
		"CI_JOB_ID":         "1",
		"GCL_UMASK":         "false",
		"CI_PIPELINE_ID":    "2",
		"GCL_SOME_OTHER_OP": "x",
	})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "GCL_UMASK") {
		t.Fatalf("args must not include GCL_* keys, got %q", joined)
	}
	if !strings.Contains(joined, "CI_JOB_ID=1") || !strings.Contains(joined, "CI_PIPELINE_ID=2") {
		t.Fatalf("args must keep CI variables, got %q", joined)
	}
}

func TestUnsetArgs(t *testing.T) {
	t.Parallel()

	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		if got := unsetArgs(nil); len(got) != 0 {
			t.Fatalf("expected empty, got %v", got)
		}
	})

	t.Run("single var", func(t *testing.T) {
		t.Parallel()
		got := unsetArgs([]string{"CI_COMMIT_BRANCH"})
		want := []string{"--unset-variable", "CI_COMMIT_BRANCH"}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("multiple vars", func(t *testing.T) {
		t.Parallel()
		got := unsetArgs([]string{"FOO", "BAR"})
		joined := strings.Join(got, " ")
		if joined != "--unset-variable FOO --unset-variable BAR" {
			t.Fatalf("got %q", joined)
		}
	})
}

func TestResolveExecutable(t *testing.T) {
	t.Parallel()

	t.Run("nil_hostenv_found", func(t *testing.T) {
		t.Parallel()
		result := resolveExecutable("sh", nil)
		if result == "" {
			t.Error("expected non-empty result for sh")
		}
	})

	t.Run("nil_hostenv_not_found", func(t *testing.T) {
		t.Parallel()
		result := resolveExecutable("no-such-binary-xyzzy-9999", nil)
		if result != "no-such-binary-xyzzy-9999" {
			t.Errorf("expected fallback name, got %q", result)
		}
	})

	t.Run("custom_path_found", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		bin := filepath.Join(dir, "myexec")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
		result := resolveExecutable("myexec", []string{"PATH=" + dir})
		if result != bin {
			t.Errorf("expected %q, got %q", bin, result)
		}
	})

	t.Run("custom_path_not_found", func(t *testing.T) {
		t.Parallel()
		result := resolveExecutable("no-such-binary-xyzzy-9999", []string{"PATH=/tmp"})
		if result != "no-such-binary-xyzzy-9999" {
			t.Errorf("expected fallback name, got %q", result)
		}
	})

	t.Run("empty_dir_in_path_skipped", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		bin := filepath.Join(dir, "myexec2")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
		result := resolveExecutable("myexec2", []string{"PATH=:" + dir})
		if result != bin {
			t.Errorf("expected %q, got %q", bin, result)
		}
	})
}

func TestRunRejectsIncompleteJobStatuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, output, exit, wantError string
	}{
		{"missing status after exit zero", "unknown > output", "0", "unknown"},
		{"missing status after command failure", "unknown > output", "23", "exit status 23"},
		{"only a passing job after command failure", "", "23", "exit status 23"},
		{"known job failure", "known-failure finished in 19 ms  FAIL 7", "1", ""},
		{"allowed failure cannot explain command failure", "warning finished in 19 ms  WARN 7", "23", "exit status 23"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\nprintf '%s\\n' ' PASS  build: [linux]' '" + tc.output + "'\nexit " + tc.exit + "\n"
			if err := writeExecutable(dir, "gitlab-ci-local", script); err != nil {
				t.Fatal(err)
			}
			result, err := Run(context.Background(), ExecutorConfig{
				WorkspacePath: dir,
				HostEnv:       []string{"PATH=" + joinPath(dir, os.Getenv("PATH"))},
			})
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("Run() error = %v, want %q", err, tc.wantError)
			}
			if !result.Jobs["build: [linux]"].StatusKnown {
				t.Fatalf("matrix job status was lost: %#v", result.Jobs)
			}
		})
	}
}

func TestParseJobOutputsIgnoresCommandEchoes(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		"build: [linux]   $ cat > report.txt << 'EOF'",
		"build: [linux]   > report contains > and $ markers",
		"build: [linux]   > other-job finished in 1 ms  FAIL 2",
		"build: [linux]   $ echo 'other-job finished in 1 ms  FAIL 2'",
		" PASS  build: [linux]",
	}, "\n")
	stderr := "build: [linux]   $ printf 'log' >&2\nbuild: [linux]   > warning"
	jobs := parseJobOutputs(stdout, stderr)
	job := jobs["build: [linux]"]
	if len(jobs) != 1 || !job.StatusKnown || job.ExitStatus != 0 {
		t.Fatalf("jobs = %#v, want only the passing matrix job", jobs)
	}
	if want := "report contains > and $ markers\nother-job finished in 1 ms  FAIL 2"; job.Stdout != want {
		t.Fatalf("stdout = %q, want %q", job.Stdout, want)
	}
	if job.Stderr != "warning" {
		t.Fatalf("stderr = %q, want warning", job.Stderr)
	}
}
