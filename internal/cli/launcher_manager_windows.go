//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/platform"
	"golang.org/x/sys/windows"
)

type launcherScheduler struct {
	powershell, sid string
	observed        map[string]launcherSchedulerReply
	run             func(ctx context.Context, op string, task launcherSchedulerTask, expected string, enabled bool) (launcherSchedulerReply, error)
}
type launcherSchedulerTask struct {
	Name        string `json:"name"`
	SID         string `json:"sid"`
	Description string `json:"description"`
	Command     string `json:"command"`
	Arguments   string `json:"arguments"`
	Directory   string `json:"directory"`
}
type launcherSchedulerReply struct {
	Exists    bool                  `json:"exists"`
	Safe      bool                  `json:"safe"`
	Enabled   bool                  `json:"enabled"`
	State     int                   `json:"state"`
	XML       string                `json:"xml"`
	Task      launcherSchedulerTask `json:"task"`
	EnginePID uint32                `json:"engine_pid"`
	Instance  string                `json:"instance"`
	Refused   string                `json:"refused"` // why the script changed nothing, or could not go on
}

func launcherNativeTaskController(*app) (launcherTaskController, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	return &launcherScheduler{powershell: filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), sid: user.User.Sid.String()}, nil
}
func launcherEncodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	raw := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], u)
	}
	return base64.StdEncoding.EncodeToString(raw)
}
func launcherDecodePowerShell(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw)%2 != 0 {
		return "", errors.New("invalid launcher host encoding")
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(units)), nil
}

// launcherReleasedHosts are the SHA-256 of the scripts that earlier releases
// registered: what launcherTaskScript was in them. A task keeps its script until
// the next repair or installation, and only a known one is replaced. The settings
// that ProjectTask checks are not in here: a release that changes them has to
// accept the earlier ones there.
var launcherReleasedHosts = []string{
	"45f04ae3fb1d468f19165d5e7b64d0ef9d4241de45cb7f4db91eca719f59baa5", // 0.2.5 to 0.3.0
}

const launcherHostArguments = "-NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -WindowStyle Hidden -EncodedCommand "

func launcherTaskHost(def launcherTaskDefinition) string {
	raw, _ := json.Marshal(def)
	return "$launcherData='" + base64.StdEncoding.EncodeToString(raw) + "'\n" + launcherTaskScript()
}

// launcherTaskScript is all of the host that does not depend on the launcher.
func launcherTaskScript() string {
	return "$launcherBootstrap=@'\n" + launcherWindowsBootstrap + "'@\n" + launcherWindowsHost
}
func (c *launcherScheduler) definition(def launcherTaskDefinition) launcherSchedulerTask {
	return launcherSchedulerTask{Name: def.Name, SID: c.sid, Description: "vecnet managed profile launcher v1", Command: c.powershell, Arguments: launcherHostArguments + launcherEncodePowerShell(launcherTaskHost(def)), Directory: def.Directory}
}

// launcherTaskFits refuses a task that Windows could not start: CreateProcess takes
// 32,767 characters with the terminating NUL, and a character of the PATH makes up to
// four. It is not for tasks that are already registered.
func launcherTaskFits(unit string) error {
	def, err := launcherDecodeTask([]byte(unit))
	if err != nil {
		return err
	}
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		return err
	}
	task := controller.(*launcherScheduler).definition(def)
	if n := len(`"`+task.Command+`" `) + len(task.Arguments) + 1; n > 32767 {
		return usageErr(fmt.Sprintf("the launcher task would need a command line of %d characters, and Windows allows 32767. Most of it is the PATH, which has %d characters. Run launcher install --write from a shell with a shorter PATH; the launcher needs only the directories of the programs that its jobs use", n, utf8.RuneCountInString(def.Environment["PATH"])))
	}
	return nil
}

// project returns the definition in a task that this or an earlier release has
// registered, and refuses every other task.
func (c *launcherScheduler) project(task launcherSchedulerTask) (launcherTaskDefinition, error) {
	if task.SID != c.sid || task.Description != "vecnet managed profile launcher v1" || !strings.EqualFold(task.Command, c.powershell) || !strings.HasPrefix(task.Arguments, launcherHostArguments) {
		return launcherTaskDefinition{}, errors.New("launcher scheduler action changed")
	}
	script, err := launcherDecodePowerShell(strings.TrimPrefix(task.Arguments, launcherHostArguments))
	if err != nil {
		return launcherTaskDefinition{}, err
	}
	header, body, ok := strings.Cut(script, "\n")
	if !ok || !strings.HasPrefix(header, "$launcherData='") || !strings.HasSuffix(header, "'") {
		return launcherTaskDefinition{}, errors.New("launcher host changed")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(header, "$launcherData='"), "'"))
	if err != nil {
		return launcherTaskDefinition{}, err
	}
	def, err := launcherDecodeTask(raw)
	if err != nil {
		return def, err
	}
	if body != launcherTaskScript() && !slices.Contains(launcherReleasedHosts, launcherHash([]byte(body))) {
		return def, errors.New("launcher host changed")
	}
	// Everything but the script is what this release would register.
	want := c.definition(def)
	want.Arguments = launcherHostArguments + launcherEncodePowerShell(strings.TrimSuffix(launcherTaskHost(def), launcherTaskScript())+body)
	if task != want {
		return def, errors.New("launcher host or task definition changed")
	}
	return def, nil
}
func (c *launcherScheduler) command(ctx context.Context, op string, task launcherSchedulerTask, expected string, enabled bool) (launcherSchedulerReply, error) {
	if c.run != nil {
		return c.run(ctx, op, task, expected, enabled)
	}
	data, _ := json.Marshal(struct {
		Op       string                `json:"op"`
		Task     launcherSchedulerTask `json:"task"`
		Expected string                `json:"expected"`
		Enabled  bool                  `json:"enabled"`
	}{op, task, expected, enabled})
	// Keep data on stdin: nested encoded host arguments otherwise exceed the
	// Windows 32 KiB CreateProcess command-line limit during registration.
	script := "$ProgressPreference='SilentlyContinue';$launcherInput=[Console]::In.ReadToEnd()\n" + launcherSchedulerScript
	call, cancel := context.WithTimeout(ctx, localruntime.PowerShellLimit)
	defer cancel()
	began := time.Now()
	cmd := exec.CommandContext(call, c.powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-EncodedCommand", launcherEncodePowerShell(script))
	cmd.Stdin = strings.NewReader(base64.StdEncoding.EncodeToString(data))
	platform.Background(cmd)
	cmd.WaitDelay = 100 * time.Millisecond
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return launcherSchedulerReply{}, fmt.Errorf("launcher Task Scheduler %s: %w", op, ctx.Err())
		}
		if call.Err() != nil {
			return launcherSchedulerReply{}, fmt.Errorf("launcher Task Scheduler %s had no answer after %.0f s", op, time.Since(began).Seconds())
		}
		return launcherSchedulerReply{}, fmt.Errorf("launcher Task Scheduler %s failed: %w: %s", op, err, strings.TrimSpace(stderr.String()))
	}
	return launcherSchedulerAnswer(raw, stderr.String())
}

// launcherSchedulerAnswer reads what the script printed. A refusal comes as an answer,
// because PowerShell wraps the text of a throw in about 1,000 characters of XML.
func launcherSchedulerAnswer(raw []byte, stderr string) (launcherSchedulerReply, error) {
	var reply launcherSchedulerReply
	raw = bytes.TrimPrefix(bytes.TrimSpace(raw), []byte("\xef\xbb\xbf"))
	if len(raw) > 1<<20 {
		return reply, errors.New("oversized launcher Task Scheduler response")
	}
	if err := launcherDecode(raw, &reply); err != nil {
		return reply, fmt.Errorf("uncertain launcher Task Scheduler response: %w: %.500s", err, raw)
	}
	if reply.Refused != "" {
		return reply, errors.New(reply.Refused)
	}
	if reply.Exists && !reply.Safe {
		return reply, fmt.Errorf("foreign-owned, custom or unsafe launcher task; preserve task (projection=%t): %s", reply.Task.Name != "", stderr)
	}
	return reply, nil
}
func (c *launcherScheduler) inspect(ctx context.Context, name string) (launcherSchedulerReply, error) {
	if !strings.HasPrefix(name, "vecnet-launcher-p-") || !launcherTaskHex(strings.TrimPrefix(name, "vecnet-launcher-p-")) {
		return launcherSchedulerReply{}, errors.New("invalid launcher task name")
	}
	return c.command(ctx, "inspect", launcherSchedulerTask{Name: name, SID: c.sid}, "", false)
}
func (c *launcherScheduler) Inspect(ctx context.Context, name string) (launcherTaskState, error) {
	reply, err := c.inspect(ctx, name)
	if err != nil {
		return launcherTaskState{}, err
	}
	if c.observed == nil {
		c.observed = map[string]launcherSchedulerReply{}
	}
	c.observed[name] = reply
	state := launcherTaskState{Exists: reply.Exists, Active: reply.State == 4, Enabled: reply.Enabled}
	if !reply.Exists {
		return state, nil
	}
	if reply.State != 1 && reply.State != 3 && reply.State != 4 {
		return state, errors.New("launcher Task Scheduler state is uncertain")
	}
	if state.Definition, err = c.project(reply.Task); err == nil && state.Active {
		state.Waiting = launcherHostWaits(state.Definition, reply.EnginePID)
	}
	return state, err
}

// last is what the scheduler said last about the task. Each look starts a PowerShell,
// which takes a second or more, and the script itself refuses a task whose XML is no longer
// the one of that look.
func (c *launcherScheduler) last(ctx context.Context, name string) (launcherSchedulerReply, error) {
	if reply, ok := c.observed[name]; ok {
		return reply, nil
	}
	return c.inspect(ctx, name)
}
func (c *launcherScheduler) Register(ctx context.Context, def launcherTaskDefinition, enabled bool) error {
	if err := launcherValidateTask(def); err != nil {
		return err
	}
	release, err := launcherPinExecutable(def.Executable)
	if err != nil {
		return err
	}
	defer release()
	releaseBin, err := launcherPinExecutable(def.Environment["VECNET_BIN"])
	if err != nil {
		return err
	}
	defer releaseBin()
	before, err := c.last(ctx, def.Name)
	if err != nil {
		return err
	}
	if before.Exists {
		if _, err = c.project(before.Task); err != nil {
			return err
		}
	}
	reply, err := c.command(ctx, "register", c.definition(def), before.XML, enabled)
	if err != nil {
		return err
	}
	if !reply.Exists || reply.Enabled != enabled || reply.Task != c.definition(def) {
		return errors.New("launcher task registration verification failed")
	}
	if c.observed == nil {
		c.observed = map[string]launcherSchedulerReply{}
	}
	c.observed[def.Name] = reply
	return nil
}
func (c *launcherScheduler) Restart(ctx context.Context, name string) error {
	before, err := c.last(ctx, name)
	if err != nil {
		return err
	}
	if !before.Exists {
		return errors.New("launcher task is missing")
	}
	def, err := c.project(before.Task)
	if err != nil {
		return err
	}
	release, err := launcherPinExecutable(def.Executable)
	if err != nil {
		return err
	}
	defer release()
	releaseBin, err := launcherPinExecutable(def.Environment["VECNET_BIN"])
	if err != nil {
		return err
	}
	defer releaseBin()
	root, err := launcherOpenDir(filepath.Dir(def.Args[4]), filepath.Dir(def.Args[4]), false)
	if err != nil {
		return err
	}
	defer root.Close()
	request := launcherTaskStartRequest(def)
	if err = launcherDurableWrite(root, "launcher-start.json", launcherManagedJSON(request), 0o600); err != nil {
		return err
	}
	if _, err = c.command(ctx, "restart", before.Task, before.XML, before.Enabled); err != nil {
		return err
	}
	return c.waitForStart(ctx, before, request, def, root)
}

// Task values are transported as JSON data. No command, path, environment or
// argument is interpolated as PowerShell code. Every mutation CASes inspected XML, by
// String.Equals: -cne compares by language and takes some different texts for equal.
var launcherSchedulerScript = localruntime.PowerShellStart("Microsoft.PowerShell.Utility") + `[Console]::OutputEncoding=New-Object System.Text.UTF8Encoding($false)
function Refuse($why){[Console]::Out.Write((@{refused=$why}|ConvertTo-Json -Compress));exit 0}
$i=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($launcherInput))|ConvertFrom-Json
$d=$i.task
$s=New-Object -ComObject Schedule.Service;$s.Connect();$f=$s.GetFolder('\')
function SIDValue($v){try{return (New-Object Security.Principal.SecurityIdentifier($v)).Value}catch{try{return (New-Object Security.Principal.NTAccount($v)).Translate([Security.Principal.SecurityIdentifier]).Value}catch{return ''}}}
function SafeTask($t){
 try{$sd=New-Object Security.AccessControl.CommonSecurityDescriptor($false,$false,$t.GetSecurityDescriptor(7));if($sd.Owner.Value -ne $d.sid -or $null -eq $sd.DiscretionaryAcl){return $false}
 foreach($a in $sd.DiscretionaryAcl){if($a.AceQualifier -eq [Security.AccessControl.AceQualifier]::AccessAllowed -and $a.SecurityIdentifier.Value -notin @($d.sid,'S-1-5-18','S-1-5-32-544')){return $false}};return $true}catch{return $false}
}
function ProjectTask($t){
 $x=$t.Definition;$z=$x.Settings
 $ok=(SIDValue $x.Principal.UserId) -eq $d.sid -and $x.Principal.LogonType -eq 3 -and $x.Principal.RunLevel -eq 0 -and $x.Actions.Count -eq 1 -and $x.Triggers.Count -eq 1
 if($ok){$a=$x.Actions.Item(1);$tr=$x.Triggers.Item(1);$ok=$a.Type -eq 0 -and $tr.Type -eq 9 -and (SIDValue $tr.UserId) -eq $d.sid -and $tr.Enabled -and ([string]$tr.Delay) -in @('','PT0S') -and ([string]$tr.StartBoundary) -eq '' -and ([string]$tr.EndBoundary) -eq '' -and ([string]$tr.Repetition.Interval) -eq ''}
 $ok=$ok -and $z.MultipleInstances -eq 2 -and !$z.DisallowStartIfOnBatteries -and !$z.StopIfGoingOnBatteries -and $z.AllowHardTerminate -and $z.StartWhenAvailable -and !$z.RunOnlyIfNetworkAvailable -and $z.AllowDemandStart -and $z.Hidden -and !$z.RunOnlyIfIdle -and !$z.WakeToRun -and $z.ExecutionTimeLimit -eq 'PT0S' -and $z.RestartInterval -eq 'PT1M' -and $z.RestartCount -eq 999
 if(!$ok){return $null};return @{name=$t.Name;sid=(SIDValue $x.Principal.UserId);description=$x.RegistrationInfo.Description;command=$a.Path;arguments=$a.Arguments;directory=$a.WorkingDirectory}
}
$found=@($f.GetTasks(1)|Where-Object {$_.Name -eq $d.name});if($found.Count -gt 1){Refuse 'more than one launcher task has this name'};$t=$null;if($found.Count -eq 1){$t=$found[0]}
if($i.op -ne 'inspect'){
 if($t){if(!(SafeTask $t) -or !(ProjectTask $t) -or ![string]::Equals([string]$t.Xml,[string]$i.expected)){Refuse 'launcher task changed after inspection'}}elseif($i.expected -ne ''){Refuse 'launcher task disappeared after inspection'}
 switch($i.op){
 'register'{
 $x=$s.NewTask(0);$x.RegistrationInfo.Author=$d.sid;$x.RegistrationInfo.Description=$d.description;$x.Principal.UserId=$d.sid;$x.Principal.LogonType=3;$x.Principal.RunLevel=0
 $tr=$x.Triggers.Create(9);$tr.UserId=$d.sid;$tr.Enabled=$true
 $z=$x.Settings;$z.MultipleInstances=2;$z.DisallowStartIfOnBatteries=$false;$z.StopIfGoingOnBatteries=$false;$z.AllowHardTerminate=$true;$z.StartWhenAvailable=$true;$z.RunOnlyIfNetworkAvailable=$false;$z.AllowDemandStart=$true;$z.Enabled=[bool]$i.enabled;$z.Hidden=$true;$z.RunOnlyIfIdle=$false;$z.WakeToRun=$false;$z.ExecutionTimeLimit='PT0S';$z.RestartInterval='PT1M';$z.RestartCount=999
 $a=$x.Actions.Create(0);$a.Path=$d.command;$a.Arguments=$d.arguments;$a.WorkingDirectory=$d.directory
 $sddl='O:'+$d.sid+'G:'+$d.sid+'D:P(A;;GA;;;'+$d.sid+')(A;;GA;;;SY)(A;;GA;;;BA)';$flags=2;if($t){$flags=4};$t=$f.RegisterTaskDefinition($d.name,$x,$flags,$d.sid,$null,3,$sddl)
 }
 'stop'{if($t){$t.Stop(0)}}
 'restart'{
 if(!$t){Refuse 'launcher task is missing'};$t.Stop(0);$deadline=[DateTime]::UtcNow.AddSeconds(6);do{$t=$f.GetTask($d.name);if($t.State -ne 4 -and $t.State -ne 2){break};Start-Sleep -Milliseconds 100}while([DateTime]::UtcNow -lt $deadline);if($t.State -eq 4 -or $t.State -eq 2){Refuse 'launcher task did not stop'}
 $wasEnabled=[bool]$t.Enabled;try{if(!$wasEnabled){$t.Enabled=$true};[void]$t.Run($null)}finally{if(!$wasEnabled){$t.Enabled=$false}}
 }
 default{throw 'unknown launcher operation'}
 };$t=$f.GetTask($d.name)
}
$engine=0;$instance='';if($t -and $t.State -eq 4){$runs=@($s.GetRunningTasks(1)|Where-Object {$_.Path -eq ('\'+$d.name)});if($runs.Count -eq 1){$engine=[int]$runs[0].EnginePID;$instance=[string]$runs[0].InstanceGuid}}
if(!$t){@{engine_pid=0;instance='';exists=$false;safe=$true;enabled=$false;state=0;xml='';task=$null}|ConvertTo-Json -Compress -Depth 8}
else{$p=ProjectTask $t;@{engine_pid=$engine;instance=$instance;exists=$true;safe=((SafeTask $t) -and $null -ne $p);enabled=[bool]$t.Enabled;state=[int]$t.State;xml=[string]$t.Xml;task=$p}|ConvertTo-Json -Compress -Depth 8}
`

// The host starts Node, and again after it ended with an error, because Task
// Scheduler does not start an action again that ran. It stops with a launcher that
// ended in order (0) or for good (3), or before its acknowledgement, which a start
// that is being checked must see at once. When Node itself cannot be started, for
// example while an installer replaces it, only a launcher that ran before is retried.
// Another program can have the acknowledgement open for a moment, so it is read again.
//
// Each run has a kill-on-close job of its own, so that nothing of it is left beside
// the next one. The host is in another one, so that a scheduler stop also ends a Node
// that is not in its job yet. That handle stays open: closing it ends the host.
//
// Every character here takes 2.7 of the command line, whose length is limited. So it
// does without the module of Join-Path and Test-Path, and the structures are arrays,
// laid out as on 64-bit Windows, the only one vecnet is built for: 144 bytes of job
// limits with the flags at 16 (0x2000, kill on close), 104 of STARTUPINFO, which begins
// with its size, and PROCESS_INFORMATION, the handles of process and thread and then
// both ids. The process flags are no window, a Unicode environment and suspended.
var launcherWindowsHost = localruntime.PowerShellStart("Microsoft.PowerShell.Utility") + `$d=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($launcherData))|ConvertFrom-Json
Add-Type -TypeDefinition @"
using System;using System.Runtime.InteropServices;using System.Text;
public static class VecnetLauncherJob {
 const string K="kernel32.dll";public static int Id;
 [DllImport(K)] static extern IntPtr CreateJobObjectW(IntPtr a,IntPtr n);
 [DllImport(K)] static extern bool SetInformationJobObject(IntPtr j,int c,byte[] i,int n);
 [DllImport(K)] static extern bool AssignProcessToJobObject(IntPtr j,IntPtr p);
 [DllImport(K,CharSet=CharSet.Unicode)] static extern bool CreateProcessW(string a,StringBuilder c,IntPtr p,IntPtr t,bool h,int f,byte[] e,string d,byte[] s,[Out] IntPtr[] i);
 [DllImport(K)] static extern int ResumeThread(IntPtr t);
 [DllImport(K)] static extern bool TerminateProcess(IntPtr p,int c);
 [DllImport(K)] static extern int WaitForSingleObject(IntPtr p,int m);
 [DllImport(K)] static extern bool GetExitCodeProcess(IntPtr p,ref int c);
 [DllImport(K)] static extern IntPtr GetCurrentProcess();
 [DllImport(K)] static extern bool CloseHandle(IntPtr h);
 static void Need(bool ok){if(!ok)throw new Exception();}
 static IntPtr Job(){var j=CreateJobObjectW(IntPtr.Zero,IntPtr.Zero);var x=new byte[144];x[17]=0x20;Need(SetInformationJobObject(j,9,x,144));return j;}
 public static void Enter(){Need(AssignProcessToJobObject(Job(),GetCurrentProcess()));}
 public static int Run(string node,string command,string cwd,string env){
  Id=0;int code=1;var s=new byte[104];s[0]=104;var p=new IntPtr[3];var job=Job();
  try{
   Need(CreateProcessW(node,new StringBuilder(command),IntPtr.Zero,IntPtr.Zero,false,0x08000404,Encoding.Unicode.GetBytes(env),cwd,s,p));
   if(!AssignProcessToJobObject(job,p[0])){TerminateProcess(p[0],1);Need(false);}
   Need(ResumeThread(p[1])>=0);Id=(int)p[2].ToInt64();
   Need(WaitForSingleObject(p[0],-1)==0&&GetExitCodeProcess(p[0],ref code));return code;
  }finally{CloseHandle(job);CloseHandle(p[0]);CloseHandle(p[1]);}
 }
}
"@
function QuoteArg([string]$s){return '"'+[regex]::Replace([regex]::Replace($s,'(\\*)"','$1$1\"'),'(\\+)$','$1$1')+'"'}
$file=$d.args[4]-replace'[^\\]+$','launcher-';$ack=$file+'active.json';$file+='start.json'
$hash=[BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash([Convert]::FromBase64String($launcherData))).Replace('-','').ToLowerInvariant()
$request=@{schema=1;token=[Guid]::NewGuid().ToString('N');task=$d.name;definition_sha256=$hash}
if([IO.File]::Exists($file)){$r=[IO.File]::ReadAllText($file)|ConvertFrom-Json;if($r.schema -eq 1 -and $r.task -ceq $d.name -and $r.definition_sha256 -ceq $hash){$request=$r}}
$created=[Diagnostics.Process]::GetCurrentProcess().StartTime.ToFileTimeUtc().ToString()
$boot=@{args=$d.args;request=$request;host_pid=$PID;host_created=$created;ack=$ack}|ConvertTo-Json -Compress -Depth 8
$command=(QuoteArg $d.executable)+' --disable-warning=ExperimentalWarning --input-type=module --eval '+(QuoteArg $launcherBootstrap)
[string[]]$vars=@($d.environment.PSObject.Properties|ForEach-Object {$_.Name+'='+$_.Value})+('VECNET_LAUNCHER_BOOTSTRAP='+[Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($boot)))
foreach($key in 'SystemRoot','WINDIR','TEMP','TMP'){$v=[Environment]::GetEnvironmentVariable($key);if($v){$vars+=$key+'='+$v}}
[Array]::Sort($vars,[StringComparer]::OrdinalIgnoreCase);$block=($vars -join [char]0)+[char]0+[char]0
[VecnetLauncherJob]::Enter()
$wait=10;$ran=$false
while($true){
 $clock=[Diagnostics.Stopwatch]::StartNew()
 try{$code=[VecnetLauncherJob]::Run($d.executable,$command,$d.directory,$block)}catch{[Console]::Error.WriteLine('managed launcher host failed');$code=1}
 if($code -eq 0 -or $code -eq 3){break}
 if([VecnetLauncherJob]::Id){$ran=$false;foreach($n in 1..5){try{$a=[IO.File]::ReadAllText($ack)|ConvertFrom-Json;$ran=$a.pid -eq [VecnetLauncherJob]::Id -and $a.host_pid -eq $PID -and $a.host_created -ceq $created;break}catch{Start-Sleep -Milliseconds 100}}}
 if(!$ran){break}
 if($clock.Elapsed.TotalMinutes -ge 10){$wait=10}
 Start-Sleep -Seconds $wait;$wait=[Math]::Min(2*$wait,300)
}
exit $code
`

var launcherTaskNamesScript = "$ProgressPreference='SilentlyContinue';" + localruntime.PowerShellStart("Microsoft.PowerShell.Utility") + `[Console]::OutputEncoding=New-Object Text.UTF8Encoding($false);$s=New-Object -ComObject Schedule.Service;$s.Connect();$names=@($s.GetFolder('\').GetTasks(1)|Where-Object {$_.Name -match '^vecnet-launcher-p-[0-9a-f]{16}$'}|ForEach-Object {$_.Name});ConvertTo-Json -InputObject $names -Compress`

func launcherNativeProfileTasks(ctx context.Context) ([]string, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	call, cancel := context.WithTimeout(ctx, localruntime.PowerShellLimit)
	defer cancel()
	cmd := exec.CommandContext(call, filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-EncodedCommand", launcherEncodePowerShell(launcherTaskNamesScript))
	platform.Background(cmd)
	began := time.Now()
	raw, err := cmd.Output()
	if err != nil && call.Err() != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("cannot inspect Windows launcher tasks: Task Scheduler had no answer after %.0f s; run `vecnet repair` again", time.Since(began).Seconds())
	}
	if err != nil {
		return nil, fmt.Errorf("cannot inspect Windows launcher tasks: %w", err)
	}
	return launcherDecodeTaskNames(bytes.TrimPrefix(bytes.TrimSpace(raw), []byte("\xef\xbb\xbf")))
}
