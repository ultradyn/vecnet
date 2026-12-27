$launcherBootstrap='aW1wb3J0IHt3cml0ZUZpbGVTeW5jLHJlbmFtZVN5bmN9IGZyb20gJ25vZGU6ZnMnO2ltcG9ydCB7cGF0aFRvRmlsZVVSTH0gZnJvbSAnbm9kZTp1cmwnOwpjb25zdCBkPUpTT04ucGFyc2UoQnVmZmVyLmZyb20ocHJvY2Vzcy5lbnYuVkVDTkVUX0xBVU5DSEVSX0JPT1RTVFJBUCwnYmFzZTY0JykudG9TdHJpbmcoJ3V0ZjgnKSk7ZGVsZXRlIHByb2Nlc3MuZW52LlZFQ05FVF9MQVVOQ0hFUl9CT09UU1RSQVA7CnByb2Nlc3MuYXJndj1bcHJvY2Vzcy5leGVjUGF0aCwuLi5kLmFyZ3Muc2xpY2UoMSldOwphd2FpdCBpbXBvcnQocGF0aFRvRmlsZVVSTChkLmFyZ3NbMV0pLmhyZWYpOwpjb25zdCBhY2s9ey4uLmQucmVxdWVzdCxwaWQ6cHJvY2Vzcy5waWQsaG9zdF9waWQ6ZC5ob3N0X3BpZCxob3N0X2NyZWF0ZWQ6ZC5ob3N0X2NyZWF0ZWQsbm9kZTpwcm9jZXNzLmV4ZWNQYXRoLGVudHJ5OmQuYXJnc1sxXSxjb25maWc6ZC5hcmdzWzRdfTsKY29uc3QgdG1wPWQuYWNrKycuJytwcm9jZXNzLnBpZCsnLnRtcCc7d3JpdGVGaWxlU3luYyh0bXAsSlNPTi5zdHJpbmdpZnkoYWNrKSx7ZmxhZzond3gnLG1vZGU6MG82MDB9KTtyZW5hbWVTeW5jKHRtcCxkLmFjayk7Cg=='
$ErrorActionPreference='Stop'
$d=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($launcherData))|ConvertFrom-Json
$source=@"
using System;using System.Diagnostics;using System.Runtime.InteropServices;
public static class VecnetLauncherJob {
 [StructLayout(LayoutKind.Sequential)] struct Basic {public Int64 A,B;public UInt32 Flags;public UIntPtr C,D;public UInt32 E;public UIntPtr F;public UInt32 G,H;}
 [StructLayout(LayoutKind.Sequential)] struct IO {public UInt64 A,B,C,D,E,F;}
 [StructLayout(LayoutKind.Sequential)] struct Extended {public Basic Basic;public IO IO;public UIntPtr A,B,C,D;}
 [DllImport("kernel32.dll",CharSet=CharSet.Unicode,SetLastError=true)] static extern IntPtr CreateJobObject(IntPtr a,string n);
 [DllImport("kernel32.dll",SetLastError=true)] static extern bool SetInformationJobObject(IntPtr j,int c,ref Extended i,uint n);
 [DllImport("kernel32.dll",SetLastError=true)] static extern bool AssignProcessToJobObject(IntPtr j,IntPtr p);
 [DllImport("kernel32.dll")] public static extern bool CloseHandle(IntPtr h);
 public static IntPtr Enter(){var h=CreateJobObject(IntPtr.Zero,null);if(h==IntPtr.Zero)throw new System.ComponentModel.Win32Exception();var x=new Extended();x.Basic.Flags=0x2000;if(!SetInformationJobObject(h,9,ref x,(uint)Marshal.SizeOf(x))||!AssignProcessToJobObject(h,Process.GetCurrentProcess().Handle)){CloseHandle(h);throw new System.ComponentModel.Win32Exception();}return h;}
}
"@
Add-Type -TypeDefinition $source
function QuoteArg([string]$s){return '"'+[regex]::Replace([regex]::Replace($s,'(\\*)"','$1$1\"'),'(\\+)$','$1$1')+'"'}
$profile=Split-Path -Parent $d.args[4];$requestPath=Join-Path $profile 'launcher-start.json';$definitionSHA=[Security.Cryptography.SHA256]::Create();try{$definitionHash=([BitConverter]::ToString($definitionSHA.ComputeHash([Convert]::FromBase64String($launcherData)))).Replace('-','').ToLowerInvariant()}finally{$definitionSHA.Dispose()}
$request=@{schema=1;token=[Guid]::NewGuid().ToString('N');task=$d.name;definition_sha256=$definitionHash}
if(Test-Path -LiteralPath $requestPath){$candidate=[IO.File]::ReadAllText($requestPath)|ConvertFrom-Json;if($candidate.schema -eq 1 -and $candidate.task -ceq $d.name -and $candidate.definition_sha256 -ceq $definitionHash){$request=$candidate}}
$boot=@{args=$d.args;request=$request;host_pid=$PID;host_created=([Diagnostics.Process]::GetCurrentProcess().StartTime.ToUniversalTime().ToFileTimeUtc().ToString());ack=(Join-Path $profile 'launcher-active.json')}|ConvertTo-Json -Compress -Depth 8
$job=[VecnetLauncherJob]::Enter();$p=New-Object Diagnostics.Process
try{
 $p.StartInfo.FileName=$d.executable;$p.StartInfo.Arguments='--disable-warning=ExperimentalWarning --input-type=module --eval '+(QuoteArg ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($launcherBootstrap))));$p.StartInfo.WorkingDirectory=$d.directory;$p.StartInfo.UseShellExecute=$false;$p.StartInfo.CreateNoWindow=$true
 $p.StartInfo.EnvironmentVariables.Clear();foreach($v in $d.environment.PSObject.Properties){$p.StartInfo.EnvironmentVariables[$v.Name]=[string]$v.Value}
 $p.StartInfo.EnvironmentVariables['VECNET_LAUNCHER_BOOTSTRAP']=[Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($boot))
 foreach($key in @('SystemRoot','WINDIR','TEMP','TMP')){if([Environment]::GetEnvironmentVariable($key)){$p.StartInfo.EnvironmentVariables[$key]=[Environment]::GetEnvironmentVariable($key)}}
 if(!$p.Start()){throw 'cannot start launcher'};$p.WaitForExit();$code=$p.ExitCode
}catch{[Console]::Error.WriteLine('managed launcher host failed');$code=1}
finally{$p.Dispose()}
# Keep the job handle until process teardown: closing a kill-on-close job while
# its host is still inside it would destroy the intended Node exit status.
# Windows closes the handle on host exit/termination, containing all descendants.
exit $code
