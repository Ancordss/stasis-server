# Run in PowerShell as Administrator to expose Stasis on the LAN.
# Adjust the profile if Windows is on a Public network (not recommended for testing).
param(
    [int]$HttpsPort = 8443,
    [int]$UdpPort = 40000
)

$ErrorActionPreference = "Stop"

function Add-StasisRule {
    param([string]$Name, [string]$Protocol, [int]$Port)
    if (Get-NetFirewallRule -DisplayName $Name -ErrorAction SilentlyContinue) {
        Remove-NetFirewallRule -DisplayName $Name
    }
    New-NetFirewallRule `
        -DisplayName $Name `
        -Direction Inbound `
        -Action Allow `
        -Protocol $Protocol `
        -LocalPort $Port `
        -Profile Private, Domain | Out-Null
}

Add-StasisRule -Name "Stasis HTTPS (TCP $HttpsPort)" -Protocol TCP -Port $HttpsPort
Add-StasisRule -Name "Stasis UDP (UDP $UdpPort)" -Protocol UDP -Port $UdpPort

Write-Host "Rules created for TCP $HttpsPort and UDP $UdpPort (Private/Domain profiles)."
Write-Host "Verify the Windows LAN IP:"
Get-NetIPAddress -AddressFamily IPv4 |
    Where-Object { $_.IPAddress -notlike '127.*' -and $_.PrefixOrigin -ne 'WellKnown' } |
    Select-Object InterfaceAlias, IPAddress, PrefixLength | Format-Table -AutoSize
