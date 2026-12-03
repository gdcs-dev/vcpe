package hwsim

import (
	"bytes"
	"context"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestOrphanReclaimerRunsScriptOnMachineWithSortedUniqueNames(t *testing.T) {
	var gotInput []byte
	var gotCommand string
	var gotArgs []string
	reclaimer, err := newOrphanReclaimer("darwin", 501, func(_ context.Context, input []byte, name string, args ...string) (CommandResult, error) {
		gotInput, gotCommand, gotArgs = input, name, append([]string(nil), args...)
		return CommandResult{Stdout: []byte(`{"reclaimed":["vcpe-0b"]}`)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reclaimed, err := reclaimer.Reclaim(context.Background(), []string{"vcpe-0b", "vcpe-0a", "vcpe-0b"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reclaimed, []string{"vcpe-0b"}) {
		t.Fatalf("reclaimed = %v", reclaimed)
	}
	wantArgs := []string{"machine", "ssh", "--", "sudo", "-n", "python3", "-", "vcpe-0a", "vcpe-0b"}
	if gotCommand != "podman" || !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("command = %s %v, want podman %v", gotCommand, gotArgs, wantArgs)
	}
	if !bytes.Equal(gotInput, []byte(orphanReclaimScript)) {
		t.Fatal("script was not passed on stdin")
	}
}

func TestOrphanReclaimerRunsLocallyAsRootOnLinux(t *testing.T) {
	if _, err := newOrphanReclaimer("linux", 1000, runScript); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("non-root error = %v", err)
	}
	var gotCommand string
	var gotArgs []string
	reclaimer, err := newOrphanReclaimer("linux", 0, func(_ context.Context, _ []byte, name string, args ...string) (CommandResult, error) {
		gotCommand, gotArgs = name, args
		return CommandResult{Stdout: []byte(`{"reclaimed":[]}`)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reclaimer.Reclaim(context.Background(), []string{"vcpe-0a"}); err != nil {
		t.Fatal(err)
	}
	if gotCommand != "python3" || !reflect.DeepEqual(gotArgs, []string{"-", "vcpe-0a"}) {
		t.Fatalf("command = %s %v", gotCommand, gotArgs)
	}
	if _, err := newOrphanReclaimer("windows", 0, runScript); err == nil {
		t.Fatal("windows reclaimer was accepted")
	}
}

func TestOrphanReclaimerSkipsMachineForNoNames(t *testing.T) {
	reclaimer, err := newOrphanReclaimer("darwin", 501, func(context.Context, []byte, string, ...string) (CommandResult, error) {
		t.Fatal("ran the reclaim script without names")
		return CommandResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed, err := reclaimer.Reclaim(context.Background(), nil); err != nil || reclaimed != nil {
		t.Fatalf("reclaimed = %v, error = %v", reclaimed, err)
	}
}

func TestOrphanReclaimerRejectsNamesItDoesNotOwn(t *testing.T) {
	reclaimer, err := newOrphanReclaimer("darwin", 501, func(context.Context, []byte, string, ...string) (CommandResult, error) {
		t.Fatal("ran the reclaim script for a foreign name")
		return CommandResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"phy0", "vcpe-", "vcpe-XYZ", "vcpe-0a; reboot", "wl0"} {
		if _, err := reclaimer.Reclaim(context.Background(), []string{name}); err == nil || !strings.Contains(err.Error(), "not a vCPE radio name") {
			t.Fatalf("Reclaim(%q) error = %v", name, err)
		}
	}
}

func TestOrphanReclaimerReportsMachineFailures(t *testing.T) {
	for _, test := range []struct {
		name   string
		result CommandResult
		want   string
	}{
		{name: "script failure", result: CommandResult{ExitCode: 1, Stderr: []byte("RuntimeError: delete radio vcpe-0a: [Errno 1] Operation not permitted\n")}, want: "exit 1: RuntimeError: delete radio vcpe-0a"},
		{name: "garbled output", result: CommandResult{Stdout: []byte("Traceback")}, want: "decode orphan reclaim response"},
		{name: "two documents", result: CommandResult{Stdout: []byte(`{"reclaimed":[]}{"reclaimed":[]}`)}, want: "expected one JSON document"},
		{name: "unrequested radio", result: CommandResult{Stdout: []byte(`{"reclaimed":["vcpe-ff"]}`)}, want: `unrequested radio "vcpe-ff"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			reclaimer, err := newOrphanReclaimer("darwin", 501, func(context.Context, []byte, string, ...string) (CommandResult, error) {
				return test.result, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reclaimer.Reclaim(context.Background(), []string{"vcpe-0a"}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestOrphanReclaimScriptCompiles(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	command := exec.Command(python, "-c", "import sys; compile(sys.stdin.read(), 'reclaim', 'exec')")
	command.Stdin = strings.NewReader(orphanReclaimScript)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("script does not compile: %v: %s", err, output)
	}
}
