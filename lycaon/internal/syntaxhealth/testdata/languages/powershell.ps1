[CmdletBinding()]
param([Parameter(Mandatory = $true)][string]$Name, [int[]]$Rows = @(1, 2), [switch]$Force)
Set-StrictMode -Version Latest; $ErrorActionPreference = 'Stop'
enum Kind { One = 1; Two }
class Store { [int]$Total = 3; [int] Area() { if ($this.Total -gt 3) { return 1 } else { return -1 } } }
function Get-Kept {
    param([object[]]$Points, [int]$Limit = 3)
    $a = 0; $b = 1
    foreach ($p in $Points) {
        if ($p.X -eq $a -and $p.Y -ne $b -and
            ($a -lt $Limit -or $b -gt 4)) {
            while ($a -lt 10 -and $b -gt 0) { $a += 2; $b-- }
        } elseif (-not $p.Y) { continue } else { break }
    }
    for ($i = 0; $i -lt 3; $i++) { if ($i -eq 1) { continue } }
    $names = @{ a = 1; 'b' = 2 }
    switch ($a) {
        1 { return $b }
        { $_ -gt 3 } { 'many' }
        default { "few $($names.a)" }
    }
    try { throw 'no' } catch [System.IO.IOException] { $b = 2 } catch { $b = 3 } finally { $a = 0 }
    $Points | Where-Object { $_.X -gt 1 } | ForEach-Object { $_.X * 2 } | Sort-Object -Descending
}
$text = @"
total $Name
"@
Get-Kept -Points @([pscustomobject]@{ X = 1; Y = 2 }) -Limit 4 | Out-Null; Write-Output $text
