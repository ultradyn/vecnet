# Reads a script and names what PowerShell would have to search the modules for: every
# command that is not built in, not a function of the script, and not from a module that
# the script has imported by its path before. Tests of this package and of cli run it.
$ErrorActionPreference='Stop';$PSModuleAutoLoadingPreference='None'
$errors=$null
$tree=[Management.Automation.Language.Parser]::ParseInput([Console]::In.ReadToEnd(),[ref]$null,[ref]$errors)
foreach($e in $errors){[Console]::Out.WriteLine('not a script: '+$e)}
$own=@($tree.FindAll({$args[0] -is [Management.Automation.Language.FunctionDefinitionAst]},$true)|ForEach-Object {$_.Name})
foreach($c in $tree.FindAll({$args[0] -is [Management.Automation.Language.CommandAst]},$true)){
 $name=$c.GetCommandName();$text=$c.Extent.Text
 if($name -eq 'Import-Module'){
  if($text -match '^Import-Module ("\$PSHOME\\Modules\\[A-Za-z.\\]+\.psd1",?)+$'){. ([scriptblock]::Create($text))}else{[Console]::Out.WriteLine('not by its path: '+$text)}
 }elseif($own -notcontains $name){
  $found=Get-Command $name -ErrorAction Ignore
  if(!$found -or ($found.ModuleName -ne 'Microsoft.PowerShell.Core' -and !(Get-Module $found.ModuleName))){[Console]::Out.WriteLine($name)}
 }
}
if($tree.Extent.Text.IndexOf('$PSModuleAutoLoadingPreference=''None''') -lt 0){[Console]::Out.WriteLine('searches for commands')}
