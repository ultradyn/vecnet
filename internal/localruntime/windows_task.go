//go:build windows

package localruntime

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/XertroV/vecnet/internal/platform"
	"golang.org/x/sys/windows"
)

type windowsTask struct {
	Schema      int    `json:"schema"`
	Name        string `json:"name"`
	SID         string `json:"sid"`
	Description string `json:"description"`
	Command     string `json:"command"`
	Arguments   string `json:"arguments"`
	Directory   string `json:"directory"`
}
type taskState struct {
	Exists     bool        `json:"exists"`
	Safe       bool        `json:"safe"`
	Enabled    bool        `json:"enabled"`
	State      int         `json:"state"`
	XML        string      `json:"xml"`
	Definition windowsTask `json:"definition"`
	Conflicts  []string    `json:"conflicts"`
	EnginePID  uint32      `json:"engine_pid"` // of the script of a running task
	// Waiting is set for a running task whose delivery ended with an error and has not
	// been started again yet.
	Waiting bool `json:"-"`
}

func windowsSID() (string, error) {
	u, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return "", e
	}
	return u.User.Sid.String(), nil
}
func systemDirectory() (string, error) { return windows.GetSystemDirectory() }
func powershellPath() (string, error) {
	dir, e := systemDirectory()
	if e != nil {
		return "", e
	}
	return filepath.Join(dir, "WindowsPowerShell/v1.0/powershell.exe"), nil
}
func windowsRoot() (string, error) { d, e := systemDirectory(); return filepath.Dir(d), e }
func taskName(home, sid string) string {
	return "vecnet-codex-delivery-" + sum([]byte(strings.ToLower(home) + "\x00" + sid))[:24]
}
func windowsQuote(s string) string {
	// Windows CommandLineToArgvW quoting; no cmd.exe or expandable shell string.
	var b strings.Builder
	b.WriteByte('"')
	n := 0
	for _, r := range s {
		if r == '\\' {
			n++
			continue
		}
		if r == '"' {
			b.WriteString(strings.Repeat("\\", n*2+1))
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Repeat("\\", n))
			b.WriteRune(r)
		}
		n = 0
	}
	b.WriteString(strings.Repeat("\\", n*2))
	b.WriteByte('"')
	return b.String()
}

// windowsDefinition generates the managed task. A release may change it: an
// installed task is recognized by its recorded definition. ProjectTask below is
// not part of that record, so a release that changes the description or the
// settings there has to accept the earlier ones too. Tests replace this function
// to be such a release.
var windowsDefinition = func(home, node, release string) ([]byte, error) {
	sid, e := windowsSID()
	if e != nil {
		return nil, e
	}
	ps, e := powershellPath()
	if e != nil {
		return nil, e
	}
	wr, e := windowsRoot()
	if e != nil {
		return nil, e
	}
	args := []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-File", filepath.Join(release, "windows-host.ps1"), "-Node", node, "-HomePath", home, "-WindowsRoot", wr, "-ReleasePath", release}
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = windowsQuote(a)
	}
	return json.MarshalIndent(windowsTask{1, taskName(home, sid), sid, "vecnet managed standalone Codex delivery v1", ps, strings.Join(q, " "), release}, "", "  ")
}

func windowsRunner(o Options) func(context.Context, string, ...string) ([]byte, error) {
	wr, _ := windowsRoot()
	sys, _ := systemDirectory()
	env := []string{"HOME=" + o.Home, "USERPROFILE=" + o.Home, "SystemRoot=" + wr, "WINDIR=" + wr, "PATH=" + filepath.Dir(o.Node) + ";" + sys, "VECNET_LOCAL_MAINTENANCE=0"}
	// Add-Type needs a writable per-user compiler temp directory. Only these
	// explicit OS paths are allowed through; application secrets never inherit.
	for _, key := range []string{"TEMP", "TMP"} {
		if v := o.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if !filepath.IsAbs(name) {
			return nil, errors.New("Windows runtime requires absolute executable paths")
		}
		c := exec.CommandContext(ctx, name, args...)
		c.Env = env
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		return output(c)
	}
}
func encodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	b := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(b[i*2:], u)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// deliveryWaits reports that the script of the running task is between two runs of
// delivery: the last acknowledgement is from this script, for the release of the task,
// and the process that wrote it has gone. A start that is under way may still have the
// file of an earlier one, and what cannot be read is not known to wait.
//
// The next run counts only once it has written its own acknowledgement. A repair in that
// moment restarts delivery that has just failed, which costs nothing but the start.
func deliveryWaits(home string, state taskState) bool {
	if !state.Exists || state.State != 4 || state.EnginePID == 0 {
		return false
	}
	engine, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, state.EnginePID)
	if e != nil {
		return false
	}
	defer windows.CloseHandle(engine)
	began, e := processBegan(engine)
	if e != nil {
		return false
	}
	path := filepath.Join(root(home), "delivery-active.json")
	if platform.CheckPath(path, false, false) != nil {
		return false
	}
	f, e := platform.Open(path)
	if e != nil {
		return false
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || info.ModTime().Before(began) {
		return false
	}
	raw, e := readLimited(f, 64<<10)
	var ack struct {
		Schema  int    `json:"schema"`
		PID     uint32 `json:"pid"`
		Release string `json:"release"`
		Node    string `json:"node"`
	}
	if e != nil || decodePrivateJSON(raw, &ack) != nil || ack.Schema != 1 || !strings.EqualFold(ack.Release, state.Definition.Directory) {
		return false
	}
	return NodeEnded(ack.PID, ack.Node, info.ModTime())
}

// NodeEnded reports whether the Node that acknowledged its start at that time has gone:
// nothing runs under its process id, or a later process with another program does. Its
// parent does not count, because the node.exe of a version manager starts the real one
// as its child. Neither does the program alone, because an installer can rename the file
// of a Node that runs. A process that cannot be looked at counts as this Node.
func NodeEnded(pid uint32, node string, acknowledged time.Time) bool {
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if e != nil {
		return pid != 0 && errors.Is(e, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	if status, e := windows.WaitForSingleObject(h, 0); e == nil && status == windows.WAIT_OBJECT_0 {
		return true
	}
	began, e := processBegan(h)
	if e != nil || !began.After(acknowledged) {
		return false
	}
	image, e := ProcessImage(h)
	return e == nil && !strings.EqualFold(image, node)
}
func processBegan(process windows.Handle) (time.Time, error) {
	var began, exit, kernel, user windows.Filetime
	e := windows.GetProcessTimes(process, &began, &exit, &kernel, &user)
	return time.Unix(0, began.Nanoseconds()), e
}

// ProcessImage is the path of the program that the process runs.
func ProcessImage(process windows.Handle) (string, error) {
	path := make([]uint16, 32768)
	n := uint32(len(path))
	if e := windows.QueryFullProcessImageName(process, 0, &path[0], &n); e != nil {
		return "", e
	}
	return windows.UTF16ToString(path[:n]), nil
}

// PowerShellStart begins a script for Windows PowerShell that uses commands of these
// modules, and of no others. By itself PowerShell searches all module directories for
// the first command that is not built in, which took 15 to 38 s on machines with many
// modules. The files are named, because a bare name is looked up in the directories of
// the user first.
func PowerShellStart(modules ...string) string {
	return "$ErrorActionPreference='Stop';$PSModuleAutoLoadingPreference='None';" + powerShellImport(modules...)
}
func powerShellImport(modules ...string) string {
	files := make([]string, len(modules))
	for i, name := range modules {
		files[i] = `"$PSHOME\Modules\` + name + `\` + name + `.psd1"`
	}
	return "Import-Module " + strings.Join(files, ",") + "\n"
}

// PowerShellLimit is for one call of the Task Scheduler. The first start of PowerShell
// has taken over 8 s.
const PowerShellLimit = 20 * time.Second

func taskCommand(ctx context.Context, o Options, op string, definition windowsTask, expected string) (taskState, error) {
	input, _ := json.Marshal(struct {
		Op         string      `json:"op"`
		Definition windowsTask `json:"definition"`
		Expected   string      `json:"expected"`
	}{op, definition, taskXMLHash(expected)})
	script := "$inputData='" + base64.StdEncoding.EncodeToString(input) + "'\n" + taskScript
	ps, e := powershellPath()
	if e != nil {
		return taskState{}, e
	}
	call, cancel := context.WithTimeout(ctx, PowerShellLimit)
	defer cancel()
	began := time.Now()
	b, e := o.Run(call, ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-EncodedCommand", encodePowerShell(script))
	if e != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return taskState{}, fmt.Errorf("managed delivery setup ran out of time, the last %.1f s of it in Task Scheduler %s; setup pending, retry repair", time.Since(began).Seconds(), op)
	}
	if e != nil && call.Err() != nil && ctx.Err() == nil {
		return taskState{}, fmt.Errorf("managed delivery Task Scheduler %s had no answer after %.0f s; setup pending, retry repair", op, time.Since(began).Seconds())
	}
	if e != nil {
		return taskState{}, fmt.Errorf("managed delivery Task Scheduler %s failed; setup pending, retry repair", op)
	}
	var state taskState
	if len(b) > 1<<20 || decodePrivateJSON(bytesWithoutBOM(b), &state) != nil {
		return state, errors.New("invalid Task Scheduler response; setup pending")
	}
	if len(state.Conflicts) > 0 {
		return state, fmt.Errorf("conflicting running launcher or legacy delivery task %s; inspect and stop or migrate it before managed delivery activation", strings.Join(state.Conflicts, ", "))
	}
	if state.Exists && !state.Safe {
		return state, fmt.Errorf("custom, foreign-owned or unsafe managed delivery task %s; refusing replacement. Look at it in Task Scheduler; once it is deleted, `vecnet repair` installs the managed task", definition.Name)
	}
	state.Waiting = deliveryWaits(o.Home, state)
	return state, nil
}
func taskXMLHash(xml string) string {
	if xml == "" {
		return ""
	}
	return sum([]byte(xml))
}
func bytesWithoutBOM(b []byte) []byte {
	return []byte(strings.TrimPrefix(strings.TrimSpace(string(b)), "\ufeff"))
}
func inspectTask(ctx context.Context, o Options, d windowsTask) (taskState, error) {
	return taskCommand(ctx, o, "inspect", d, "")
}
func sameTask(raw []byte, task windowsTask) bool {
	var known windowsTask
	return decodePrivateJSON(raw, &known) == nil && known == task
}

// acceptTask recognizes the scheduled task by what vecnet recorded about it: the
// definition file, when a manifest names its hash. After a failed registration that
// file is one release ahead of the task, and it can be missing, so what this build
// generates for the manifests counts as well. While an activation is unfinished, so
// does a saved definition, whose manifest a later upgrade may have replaced.
func acceptTask(state taskState, home string, unit []byte, old, pending *manifest) error {
	if !state.Exists {
		return nil
	}
	for _, m := range []*manifest{old, pending} {
		if m == nil {
			continue
		}
		generated, e := windowsDefinition(home, m.Node, m.Release)
		if e != nil {
			return e
		}
		if sameTask(generated, state.Definition) || sum(unit) == m.UnitHash && sameTask(unit, state.Definition) {
			return nil
		}
	}
	if pending != nil {
		if known, e := taskBackedUp(home, state.Definition); known || e != nil {
			return e
		}
	}
	return customTask(home)
}

// taskBackedUp finds the scheduled task among the definitions that backUpUnit
// saved. See backedUp for when to ask.
func taskBackedUp(home string, task windowsTask) (bool, error) {
	sid, e := windowsSID()
	if e != nil {
		return false, e
	}
	if task.SID != sid || task.Name != taskName(home, sid) || filepath.Dir(task.Directory) != root(home) || !validHash(filepath.Base(task.Directory)) {
		return false, nil
	}
	dir := filepath.Join(root(home), unitBackups)
	if e = checkPath(home, dir); e != nil {
		return false, e
	}
	entries, e := os.ReadDir(dir)
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	for _, entry := range entries {
		hash, ok := strings.CutSuffix(entry.Name(), unitBackupSuffix)
		if !ok {
			continue
		}
		raw, e := readPrivate(filepath.Join(dir, entry.Name()), 64<<10)
		if e == nil && sum(raw) == hash && sameTask(raw, task) {
			return true, nil
		}
	}
	return false, nil
}

// customTask names both places, because either can hold what was not recognized.
func customTask(home string) error {
	sid, e := windowsSID()
	if e != nil {
		return e
	}
	return fmt.Errorf("custom or modified managed delivery task; refusing replacement. Look at the scheduled task %s and at %s; once both are deleted, `vecnet repair` installs the managed task", taskName(home, sid), unitPath(home))
}
func windowsReadUnit(home string) ([]byte, error) {
	if e := checkPath(home, root(home)); e != nil {
		return nil, e
	}
	b, e := readPrivate(unitPath(home), 64<<10)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, fmt.Errorf("managed delivery task definition %s: %w; once that file is deleted, `vecnet repair` writes it again", unitPath(home), e)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("empty managed delivery task definition %s; once that file is deleted, `vecnet repair` writes it again", unitPath(home))
	}
	return b, nil
}
func waitTask(ctx context.Context, o Options, d windowsTask, running bool) (taskState, error) {
	for {
		state, e := inspectTask(ctx, o, d)
		if e != nil {
			return state, e
		}
		if running && state.Exists && state.State == 4 && state.Definition == d && state.Enabled {
			return state, nil
		}
		if !running && (!state.Exists || state.State != 4 && state.State != 2) {
			return state, nil
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return state, errors.New("managed delivery Task Scheduler activation verification timed out; setup pending")
		case <-timer.C:
		}
	}
}

// COM is called in a short-lived, hidden PowerShell process through Options.Run,
// preserving an isolated service boundary for tests. Untrusted values are JSON
// data, not interpolated code. Mutations compare the exact inspected XML again.
var taskScript = "$ProgressPreference='SilentlyContinue'\n" + PowerShellStart("Microsoft.PowerShell.Utility", "Microsoft.PowerShell.Management") + `[Console]::OutputEncoding=New-Object System.Text.UTF8Encoding($false)
$i=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($inputData)) | ConvertFrom-Json
$d=$i.definition
$s=New-Object -ComObject Schedule.Service
$s.Connect()
$f=$s.GetFolder('\')
function HashXML([string]$xml) { $hash=[Security.Cryptography.SHA256]::Create();try{return ([BitConverter]::ToString($hash.ComputeHash([Text.Encoding]::UTF8.GetBytes($xml)))).Replace('-','').ToLowerInvariant()}finally{$hash.Dispose()} }
function SafeTask($t) {
 try {
  $sd=New-Object System.Security.AccessControl.CommonSecurityDescriptor($false,$false,$t.GetSecurityDescriptor(7))
  if($sd.Owner.Value -ne $d.sid -or $null -eq $sd.DiscretionaryAcl){return $false}
  foreach($a in $sd.DiscretionaryAcl) { if($a.AceQualifier -eq [Security.AccessControl.AceQualifier]::AccessAllowed -and $a.SecurityIdentifier.Value -notin @($d.sid,'S-1-5-18','S-1-5-32-544')) {return $false} }
  return $true
 } catch {return $false}
}
function SIDValue($value) { try {return (New-Object Security.Principal.SecurityIdentifier($value)).Value} catch {try {return (New-Object Security.Principal.NTAccount($value)).Translate([Security.Principal.SecurityIdentifier]).Value} catch {return ""}} }
function ProjectTask($t) {
 $x=$t.Definition
 $ok=(SIDValue $x.Principal.UserId) -eq $d.sid -and $x.Principal.LogonType -eq 3 -and $x.Principal.RunLevel -eq 0 -and $x.Actions.Count -eq 1 -and $x.Triggers.Count -eq 1
 if($ok){$a=$x.Actions.Item(1);$tr=$x.Triggers.Item(1);$ok=$a.Type -eq 0 -and $tr.Type -eq 9 -and (SIDValue $tr.UserId) -eq $d.sid -and $tr.Enabled -and [string]$tr.Delay -eq '' -and [string]$tr.StartBoundary -eq '' -and [string]$tr.EndBoundary -eq '' -and [string]$tr.Repetition.Interval -eq '' -and [string]$tr.Repetition.Duration -eq '' -and !$tr.Repetition.StopAtDurationEnd}
 $z=$x.Settings
 $ok=$ok -and $z.MultipleInstances -eq 2 -and !$z.DisallowStartIfOnBatteries -and !$z.StopIfGoingOnBatteries -and $z.AllowHardTerminate -and $z.StartWhenAvailable -and !$z.RunOnlyIfNetworkAvailable -and $z.AllowDemandStart -and $z.Hidden -and !$z.RunOnlyIfIdle -and !$z.WakeToRun -and $z.ExecutionTimeLimit -eq 'PT0S' -and $z.RestartInterval -eq 'PT1M' -and $z.RestartCount -eq 999 -and [string]$z.DeleteExpiredTaskAfter -eq '' -and $z.Priority -eq 7 -and [string]$z.NetworkSettings.Id -eq '' -and [string]$z.NetworkSettings.Name -eq ''
 if(!$ok){return $null}
 if((SIDValue $x.RegistrationInfo.Author) -ne $d.sid -or $x.RegistrationInfo.Description -ne 'vecnet managed standalone Codex delivery v1'){return $null}
 return @{schema=1;name=$t.Name;sid=(SIDValue $x.Principal.UserId);description=$x.RegistrationInfo.Description;command=$a.Path;arguments=$a.Arguments;directory=$a.WorkingDirectory}
}
$tasks=@($f.GetTasks(1))
$found=@($tasks | Where-Object {$_.Name -eq $d.name})
if($found.Count -gt 1){throw 'ambiguous task'}
$t=$null
if($found.Count -eq 1){$t=$found[0]}
$conflicts=@($tasks | Where-Object {($_.Name -like 'vecnet-launcher*' -or $_.Name -like 'vecnet-delivery*' -or ($_.Name -like 'vecnet-codex-delivery*' -and $_.Name -ne $d.name)) -and ($_.State -eq 4 -or $_.State -eq 2)} | ForEach-Object {$_.Name})
if($i.op -eq 'verify') {
 if(!$t -or $t.State -ne 4 -or !(SafeTask $t) -or !(ProjectTask $t)){throw 'task not active'}
 $ack=Join-Path (Split-Path $d.directory) 'delivery-active.json'
 $deadline=[DateTime]::UtcNow.AddSeconds(8)
 do {
  if(Test-Path -LiteralPath $ack){$v=[IO.File]::ReadAllText($ack)|ConvertFrom-Json;if($v.schema -eq 1 -and $v.release -eq $d.directory){$p=Get-Process -Id $v.pid -ErrorAction SilentlyContinue;if($p -and $p.Path -eq $v.node){break}}}
  Start-Sleep -Milliseconds 150
 } while([DateTime]::UtcNow -lt $deadline)
 if(!$p){throw 'delivery child did not acknowledge startup'}
 $instances=@($s.GetRunningTasks(1) | Where-Object {$_.Path -eq ('\'+$d.name)});if($instances.Count -ne 1){throw 'ambiguous running instance'}
 ` + powerShellImport("CimCmdlets") + ` $child=Get-CimInstance Win32_Process -Filter ('ProcessId='+$v.pid)
 if(!$child -or $child.ParentProcessId -ne $instances[0].EnginePID){throw 'delivery acknowledgement is not the scheduled child'}
 Start-Sleep -Milliseconds 500
 $t=$f.GetTask($d.name)
 if($t.State -ne 4 -or $p.HasExited){throw 'delivery exited during activation'}
}
elseif($i.op -ne 'inspect') {
 if($conflicts.Count -gt 0){throw 'conflicting task'}
 if($t){if(!(SafeTask $t) -or !(ProjectTask $t) -or (HashXML $t.Xml) -cne $i.expected){throw 'task changed after inspection'}}elseif($i.expected -ne ''){throw 'task disappeared'}
 switch($i.op){
  'stop' {if($t){$t.Stop(0)}}
  'register' {
   if($t -and ($t.State -eq 4 -or $t.State -eq 2)){throw 'task must stop before update'}
   $x=$s.NewTask(0)
   $x.RegistrationInfo.Author=$d.sid
   $x.RegistrationInfo.Description=$d.description
   $x.Principal.UserId=$d.sid;$x.Principal.LogonType=3;$x.Principal.RunLevel=0
   $tr=$x.Triggers.Create(9);$tr.UserId=$d.sid;$tr.Enabled=$true
   $z=$x.Settings
   $z.MultipleInstances=2;$z.DisallowStartIfOnBatteries=$false;$z.StopIfGoingOnBatteries=$false;$z.AllowHardTerminate=$true;$z.StartWhenAvailable=$true;$z.RunOnlyIfNetworkAvailable=$false;$z.AllowDemandStart=$true;$z.Enabled=$true;$z.Hidden=$true;$z.RunOnlyIfIdle=$false;$z.WakeToRun=$false;$z.ExecutionTimeLimit='PT0S';$z.RestartInterval='PT1M';$z.RestartCount=999
   $a=$x.Actions.Create(0);$a.Path=$d.command;$a.Arguments=$d.arguments;$a.WorkingDirectory=$d.directory
   $sddl='O:'+$d.sid+'G:'+$d.sid+'D:P(A;;GA;;;'+$d.sid+')(A;;GA;;;SY)(A;;GA;;;BA)'
   $flags=2;if($t){$flags=4}
   $t=$f.RegisterTaskDefinition($d.name,$x,$flags,$d.sid,$null,3,$sddl)
  }
  'enable' {if(!$t){throw 'missing task'};$t.Enabled=$true}
  'start' {if(!$t){throw 'missing task'};[void]$t.Run($null)}
  default {throw 'unknown task operation'}
 }
 if($t){$t=$f.GetTask($d.name)}
}
$engine=0;if($t -and $t.State -eq 4){try{$runs=@($s.GetRunningTasks(1) | Where-Object {$_.Path -eq ('\'+$d.name)});if($runs.Count -eq 1){$engine=[int]$runs[0].EnginePID}}catch{}}
if(!$t){@{exists=$false;safe=$true;enabled=$false;state=0;xml='';definition=$null;conflicts=$conflicts;engine_pid=0} | ConvertTo-Json -Compress -Depth 6}
else {$projection=ProjectTask $t;@{exists=$true;safe=((SafeTask $t) -and $null -ne $projection);enabled=[bool]$t.Enabled;state=[int]$t.State;xml=[string]$t.Xml;definition=$projection;conflicts=$conflicts;engine_pid=$engine} | ConvertTo-Json -Compress -Depth 6}
`
