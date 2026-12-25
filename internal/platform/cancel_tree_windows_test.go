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
// names the parent, and started while that one ran, may be ended.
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
	life, ok := processLife(windows.CurrentProcess())
	if !ok || life.ended < time.Now().Add(time.Hour).UnixNano() {
		t.Fatalf("this process lives from %d to %d", life.born, life.ended)
	}
	until := time.Now().Add(time.Second)
	now, hour := time.Now().UnixNano(), time.Hour.Nanoseconds()
	killChild(pid, me+4, life, until)                             // the child of another process
	killChild(pid, me, lifetime{now + hour, now + 2*hour}, until) // older than its parent
	killChild(pid, me, lifetime{life.born, now - hour}, until)    // started after its parent ended
	select {
	case <-ended:
		t.Fatal("a process that is no child was ended")
	case <-time.After(200 * time.Millisecond):
	}
	killChild(pid, me, life, until)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the child still runs")
	}
}

func TestProcessLifeOfAnEndedProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	life, ok := processLife(h)
	if hour := time.Hour.Nanoseconds(); !ok || life.ended < life.born || life.ended > life.born+hour {
		t.Fatalf("the ended process lived from %d to %d", life.born, life.ended)
	}
}
