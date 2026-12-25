package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/testutil"
)

// A `session send` refused because a question or a menu is open in the
// target session, nothing typed, names --queue, which delivers the message
// once the question is answered, as the refusal at a busy session does. It
// does not when the caller cannot use --queue (--no-wait and the other flags
// --queue is refused with, the queue's own child). These run the real
// `session send` against a real tmux pane drawing the question.

const questionQueueHelperEnv = "AGENT_DECK_QUESTION_QUEUE_HELPER_PROCESS"

// questionQueueHelper is what the helper process tells its parent: the tmux
// dir its TestMain isolated (os.Exit in handleSessionSend skips that
// cleanup, so the parent reaps the server), the pane to read, and when the
// send began.
type questionQueueHelper struct {
	TmuxTmpdir string `json:"tmux_tmpdir"`
	Socket     string `json:"socket"`
	Session    string `json:"session"`
	SendStart  int64  `json:"send_start_unix_nano"`
}

// TestQuestionQueueHelperProcess is re-exec'd by
// TestQuestionOpen_SendRefusesAndNamesQueue: handleSessionSend exits the
// process on a refusal.
func TestQuestionQueueHelperProcess(t *testing.T) {
	if os.Getenv(questionQueueHelperEnv) != "1" {
		return
	}
	env := func(k string) string { return os.Getenv("AGENT_DECK_QUESTION_QUEUE_" + k) }
	info := questionQueueHelper{TmuxTmpdir: os.Getenv("TMUX_TMPDIR")}
	save := func() {
		b, _ := json.Marshal(info)
		if err := os.WriteFile(env("INFO_FILE"), b, 0o600); err != nil {
			t.Fatalf("write helper info: %v", err)
		}
	}
	save() // before any tmux server starts, so the parent can always reap it
	var args []string
	if err := json.Unmarshal([]byte(env("ARGS")), &args); err != nil {
		t.Fatalf("args: %v", err)
	}

	inst := session.NewInstanceWithTool(env("TITLE"), env("WORK_DIR"), env("TOOL"))
	inst.Status = session.StatusRunning
	inst.GroupPath = session.DefaultGroupPath
	sess := inst.GetTmuxSession()
	// cat echoes what is typed, so a message typed into the question shows up.
	if err := sess.Start("sh -c 'cat \"" + env("PANE_FILE") + "\"; exec cat'"); err != nil {
		t.Fatalf("start pane: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if pane, _ := sess.CapturePaneFresh(); strings.Contains(pane, env("READY")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("question never rendered")
		}
	}
	storage, err := session.NewStorageWithProfile(env("PROFILE"))
	if err != nil {
		t.Fatalf("NewStorageWithProfile: %v", err)
	}
	if err := saveSessionData(storage, []*session.Instance{inst}, nil); err != nil {
		t.Fatalf("seed save: %v", err)
	}
	if err := storage.Close(); err != nil {
		t.Fatalf("close seed storage: %v", err)
	}
	info.Socket, info.Session, info.SendStart = sess.SocketName, sess.Name, time.Now().UnixNano()
	save()
	handleSessionSend(env("PROFILE"), append(args, env("TITLE"), env("MESSAGE")))
	os.Exit(0)
}

// readQuestionQueueHelper reads what the helper wrote to file.
func readQuestionQueueHelper(file string) (questionQueueHelper, error) {
	var info questionQueueHelper
	b, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(b, &info)
	}
	return info, err
}

func TestQuestionOpen_SendRefusesAndNamesQueue(t *testing.T) {
	skipIfNoTmuxBinaryCLI(t)
	read := func(parts ...string) []byte {
		b, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	askQuestion := read("internal", "tmux", "testdata", "background_work", "workflow-ask-question.txt")
	openCode := read("internal", "send", "testdata", "input_boxes", "opencode-120-question.txt")
	// Without its options row the OpenCode question is no menu: the gate
	// reads a question in the place of the input box (inputBoxRefusal).
	var openCodeNoOptions []byte
	for _, line := range strings.SplitAfter(string(openCode), "\n") {
		if !strings.Contains(line, "enter confirm") {
			openCodeNoOptions = append(openCodeNoOptions, line...)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	session.ClearUserConfigCache()
	t.Cleanup(session.ClearUserConfigCache)

	for _, tc := range []struct {
		name     string
		tool     string
		pane     []byte
		ready    string // on the pane once the question is drawn
		args     []string
		delivery string // the JSON verdict's delivery; "" for text output
		says     string // in the refusal: which one it is
		hint     bool   // the refusal names --queue
	}{
		// The readiness wait passes at the question; the composer guard holds
		// for its bound, then refuses.
		{name: "claude-plain", tool: "claude", pane: askQuestion, ready: "Enter to select", args: []string{"--timeout", "60s"}, says: "not sent, a question is open", hint: true},
		// The input gate: a menu, a question in the place of the input box,
		// and a screen with no input box under a question.
		{name: "opencode-menu", tool: "opencode", pane: openCode, ready: "Permission required", args: []string{"--timeout", "30s"}, says: "interactive menu open", hint: true},
		{name: "opencode-question", tool: "opencode", pane: openCodeNoOptions, ready: "Permission required", args: []string{"--timeout", "30s"}, says: "waiting for you in the session", hint: true},
		{name: "pi-no-box", tool: "pi", pane: read("internal", "send", "testdata", "questions", "pi-80x24-40lines-question.ansi"), ready: "~/proj (master)", args: []string{"--timeout", "30s"}, says: "a question may be open", hint: true},
		// --require-input-prompt: the readiness wait refuses the menu.
		{name: "codex-guarded", tool: "codex", pane: []byte(issue3469CodexApproval), ready: "› 1.", args: []string{"--require-input-prompt", "--codex-composer-fallback", "--timeout", "30s"}, says: "interactive menu open: input prompt unavailable", hint: true},
		// No --queue where it cannot be used: --no-wait refuses it, and the
		// queue's children (session send's worker, session queue release's
		// guarded child) are already queued.
		{name: "claude-no-wait", tool: "claude", pane: askQuestion, ready: "Enter to select", args: []string{"--json", "--no-wait"}, delivery: deliveryComposerBlocked, says: "not sent, a question is open"},
		{name: "claude-queue-worker", tool: "claude", pane: askQuestion, ready: "Enter to select", args: []string{"--json", "--queue-worker"}, delivery: deliveryComposerBlocked, says: "not sent, a question is open"},
		{name: "claude-queue-release", tool: "claude", pane: askQuestion, ready: "Enter to select", args: []string{"--json", "--queue-worker", "--require-input-prompt", "--no-wait"}, delivery: deliveryMenuOpen, says: "input prompt unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			paneFile, infoFile := filepath.Join(dir, "pane.txt"), filepath.Join(dir, "helper.json")
			if err := os.WriteFile(paneFile, tc.pane, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				info, err := readQuestionQueueHelper(infoFile)
				if err != nil || info.TmuxTmpdir == "" {
					return
				}
				if !strings.HasPrefix(filepath.Base(info.TmuxTmpdir), "ad-tmux-") {
					t.Errorf("helper tmux dir %q is not an isolated test dir; left alone", info.TmuxTmpdir)
					return
				}
				testutil.KillTmuxServersUnder(info.TmuxTmpdir)
				_ = os.RemoveAll(info.TmuxTmpdir)
			})
			const message = "QUESTION QUEUE MESSAGE MUST NOT BE TYPED"
			args, _ := json.Marshal(tc.args)
			var env []string
			for _, e := range os.Environ() {
				if strings.HasPrefix(e, "HOME=") || strings.HasPrefix(e, "XDG_") || strings.HasPrefix(e, "AGENTDECK_PROFILE=") {
					continue
				}
				env = append(env, e)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQuestionQueueHelperProcess$")
			cmd.Env = append(env,
				questionQueueHelperEnv+"=1",
				"AGENT_DECK_TASK6_HELPER_PROCESS=1",
				"HOME="+home,
				"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
				"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"),
				"XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
				"AGENT_DECK_QUESTION_QUEUE_PROFILE=_test_question_queue_"+tc.name,
				"AGENT_DECK_QUESTION_QUEUE_TITLE=question-queue-"+tc.name,
				"AGENT_DECK_QUESTION_QUEUE_TOOL="+tc.tool,
				"AGENT_DECK_QUESTION_QUEUE_WORK_DIR="+dir,
				"AGENT_DECK_QUESTION_QUEUE_PANE_FILE="+paneFile,
				"AGENT_DECK_QUESTION_QUEUE_READY="+tc.ready,
				"AGENT_DECK_QUESTION_QUEUE_INFO_FILE="+infoFile,
				"AGENT_DECK_QUESTION_QUEUE_MESSAGE="+message,
				"AGENT_DECK_QUESTION_QUEUE_ARGS="+string(args),
			)
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			runErr := cmd.Run()
			done := time.Now()
			output := stdout.String() + stderr.String()
			info, err := readQuestionQueueHelper(infoFile)
			if err != nil || info.SendStart == 0 {
				t.Fatalf("the helper never reached the send (%v): exit=%v\n%s", err, runErr, output)
			}
			elapsed := done.Sub(time.Unix(0, info.SendStart))
			t.Logf("exit=%v, send took %s\n%s", runErr, elapsed.Round(time.Millisecond), output)

			// The tmux server outlives the helper: read its pane from here.
			time.Sleep(300 * time.Millisecond)
			socket := filepath.Join(info.TmuxTmpdir, fmt.Sprintf("tmux-%d", os.Getuid()), cmp.Or(info.Socket, "default"))
			pane, err := exec.Command("tmux", "-S", socket, "capture-pane", "-p", "-J", "-t", info.Session).Output()
			if err != nil {
				t.Fatalf("cannot read the pane at %s (%v): whether the send typed is unknown", socket, err)
			}
			if strings.Contains(string(pane), message) {
				t.Fatalf("the send typed into the open question; pane:\n%s", pane)
			}
			if runErr == nil {
				t.Fatalf("a send to an open question exited 0")
			}
			reason := output
			if tc.delivery != "" {
				out := stdout.String()
				if i := strings.Index(out, "{"); i >= 0 {
					out = out[i:]
				}
				var result map[string]interface{}
				if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &result); err != nil {
					t.Fatalf("no JSON verdict: %v", err)
				}
				if result["delivery"] != tc.delivery {
					t.Fatalf("delivery=%v, want %q; verdict=%v", result["delivery"], tc.delivery, result)
				}
				if outcome, _ := classifyChild(result, 1); outcome != childNotSent {
					t.Fatalf("queue outcome=%v, want not sent; verdict=%v", outcome, result)
				}
				reason, _ = result["error"].(string)
			}
			if !strings.Contains(reason, tc.says) {
				t.Fatalf("refusal %q is not the one this case reaches (%q)", reason, tc.says)
			}
			if n := strings.Count(reason, "--queue"); tc.hint && n != 1 {
				t.Fatalf("refusal %q does not name --queue (once), which delivers the message once the question is answered", reason)
			} else if !tc.hint && n != 0 {
				t.Fatalf("refusal %q names --queue, which this send cannot use", reason)
			}
			// The composer guard holds for 10 s before it refuses; the rest is
			// slack for a loaded 2-CPU runner.
			if elapsed > 40*time.Second {
				t.Fatalf("refused after %s, want under 40s", elapsed.Round(time.Millisecond))
			}
		})
	}
}
