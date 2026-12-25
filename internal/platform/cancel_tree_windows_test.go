//go:build windows

package platform

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSleepingChildHelper(t *testing.T) {
	if os.Getenv("VECNET_TEST_SLEEPING_CHILD") == "" {
		return
	}
	time.Sleep(time.Minute)
}

// Security: Windows gives the id of a process that ended to a new one, so an
// entry of the process list can name a stranger. Only a process that itself
// names the parent, and is not older than it, may be ended.
func TestKillChildSparesStrangers(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSleepingChildHelper$")
	cmd.Env = append(os.Environ(), "VECNET_TEST_SLEEPING_CHILD=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	defer func() { _ = cmd.Process.Kill(); <-ended }()
	pid, me := uint32(cmd.Process.Pid), uint32(os.Getpid())
	born, ok := processBorn(windows.CurrentProcess())
	if !ok {
		t.Fatal("this process has no start time")
	}
	killChild(pid, me+4, born)                               // the child of another process
	killChild(pid, me, time.Now().Add(time.Hour).UnixNano()) // older than its parent
	select {
	case <-ended:
		t.Fatal("a process that is no child was ended")
	case <-time.After(200 * time.Millisecond):
	}
	killChild(pid, me, born)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the child still runs")
	}
}
