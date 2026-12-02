$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot '../scripts/install.ps1') -Dir $PSScriptRoot

foreach ($case in @(
  @{ Current = '';                         Add = $true;  Expected = 'C:\Hub' },
  @{ Current = 'C:\Tools';                 Add = $true;  Expected = 'C:\Tools;C:\Hub' },
  @{ Current = 'C:\Hub\;C:\Tools';         Add = $true;  Expected = 'C:\Hub\;C:\Tools' },
  @{ Current = 'C:\Hub;C:\Tools;C:\hub\';  Add = $true;  Expected = 'C:\Hub;C:\Tools' },
  @{ Current = 'C:\One;C:\Two;C:\Hub';     Add = $true;  Expected = 'C:\One;C:\Two;C:\Hub' },
  @{ Current = 'C:\Tools;C:\Hub;C:\hub\';  Add = $false; Expected = 'C:\Tools' },
  @{ Current = 'C:\Hub';                   Add = $false; Expected = '' }
)) {
  $actual = Get-UpdatedUserPath $case.Current 'C:\Hub' $case.Add
  if ($actual -cne $case.Expected) {
    throw "PATH '$($case.Current)' (add=$($case.Add)): expected '$($case.Expected)', got '$actual'."
  }
}

if ($env:OS -eq 'Windows_NT') {
  $path = 'HKCU:\Software\t3code-proxy-path-test-' + [guid]::NewGuid().ToString('N')
  try {
    New-Item -Path $path | Out-Null
    foreach ($kind in @('String', 'ExpandString')) {
      New-ItemProperty -LiteralPath $path -Name Path -Value '%USERPROFILE%\bin' -PropertyType $kind -Force | Out-Null
      Set-UserPath 'C:\Hub' $true $path
      $key = Get-Item -LiteralPath $path
      try {
        if ($key.GetValueKind('Path') -ne $kind -or
            $key.GetValue('Path', $null, 'DoNotExpandEnvironmentNames') -cne '%USERPROFILE%\bin;C:\Hub') {
          throw "User PATH lost its raw value or $kind registry type."
        }
      } finally { $key.Dispose() }
    }
    $original = '%USERPROFILE%\bin;C:\Tools'
    New-ItemProperty -LiteralPath $path -Name Path -Value $original -PropertyType ExpandString -Force | Out-Null
    Set-UserPath (Join-Path $env:USERPROFILE 'bin') $true $path
    $key = Get-Item -LiteralPath $path
    try {
      if ($key.GetValue('Path', $null, 'DoNotExpandEnvironmentNames') -cne $original) {
        throw 'Reinstalling replaced an existing variable-backed PATH entry or changed its position.'
      }
    } finally { $key.Dispose() }
  } finally { Remove-Item -LiteralPath $path -ErrorAction SilentlyContinue }
}
