# Script Development Guide

Learn how to write custom scripts for the agent.

## Overview

The agent's extensibility comes from **scripts**, not built-in features. This keeps the agent lightweight while allowing unlimited customization.

**Design Philosophy:**
- Agent = Dumb executor
- Scripts = Business logic
- Simple over clever

---

## Script Types

Scripts are off until `commands.scripts_directory` names a directory, and the
agent refuses to start if that directory does not exist. There is no default.
The locations below are the conventional ones the install guides use.

### PowerShell Scripts (Windows)

**Extension:** `.ps1`
**Location:** `C:\ProgramData\Agent\Scripts\`
**Executor:** PowerShell 5.1+

### Bash/Shell Scripts (Linux/FreeBSD)

**Extension:** `.sh`
**Location:** `/opt/agent/scripts/` (Linux), `/usr/local/etc/agent/scripts/` (FreeBSD)
**Executor:** the script's own shebang line. The file must be executable (`chmod +x`).

### How a script is requested and run

Request a script by its **bare filename**, with no directory:

```json
{"command": "get-docker-status.sh"}
```

The agent looks for that name directly inside `commands.scripts_directory` and
runs the file it finds. Scripts are started directly, never through a shell:
on Linux and FreeBSD the kernel runs the file using its shebang, and on Windows
the agent runs `powershell.exe -File <path>`. A script's `exit N` is the
`exit_code` the agent reports.

These requests are refused:

- A full or relative path, even one that points into the scripts directory
  (`/opt/agent/scripts/x.sh`, `sub/x.sh`, `..\x.ps1`)
- A name that isn't a regular file directly inside the scripts directory

Scripts take no arguments. That's deliberate: arguments are where injection
lives. If you need a variant, write a second script. A PowerShell `param()`
block still works for defaults, because nothing ever overrides them.

The reply's `output` is what the script wrote to stdout followed by what it
wrote to stderr. Anything a script prints to stderr, such as `set -x` tracing,
ends up after its JSON.

---

## Best Practices

### 1. Always Return JSON

Scripts should return JSON for consistent parsing:

**PowerShell:**
```powershell
$result = @{
    status = "success"
    data = @{
        cpu_count = (Get-WmiObject Win32_ComputerSystem).NumberOfLogicalProcessors
        memory_gb = [math]::Round((Get-WmiObject Win32_ComputerSystem).TotalPhysicalMemory/1GB, 2)
    }
}

$result | ConvertTo-Json -Compress
```

**Bash:**
```bash
#!/bin/bash

jq -cn --argjson cpus "$(nproc)" --argjson mem "$(free -g | awk '/Mem:/{print $2}')" \
  '{status: "success", data: {cpu_count: $cpus, memory_gb: $mem}}'
```

**Build JSON with a tool, not with `echo`.** A value that holds a quote, a
backslash or a newline, which command output often does, makes hand-built JSON
invalid. PowerShell has `ConvertTo-Json`. In a shell script use `jq`
(`apt install jq`, `pkg install jq` on FreeBSD); its `--arg` escapes a string
for you. The examples below use it wherever a value comes from command output.

### 2. Handle Errors Gracefully

**PowerShell:**
```powershell
try {
    $result = Get-SomeData
    @{
        status = "success"
        data = $result
    } | ConvertTo-Json -Compress
}
catch {
    @{
        status = "error"
        error = $_.Exception.Message
    } | ConvertTo-Json -Compress
    exit 1
}
```

**Bash:**
```bash
#!/bin/bash

if result=$(some_command 2>&1); then
    jq -cn --arg r "$result" '{status: "success", data: $r}'
    exit 0
else
    jq -cn --arg r "$result" '{status: "error", error: $r}'
    exit 1
fi
```

### 3. Use Timeouts

Agent has a default 30-second timeout (`commands.timeout`, 5s–5m), and a
timeout kills the script and everything it started. Keep scripts fast:

**Avoid:**
```powershell
# BAD: Long-running operations
Start-Sleep -Seconds 60
```

**Do:**
```powershell
# GOOD: Quick data collection
Get-Process | Select-Object -First 10
```

### 4. No External Dependencies

Scripts should work with standard tools:

**PowerShell:**
- Use built-in cmdlets
- Avoid third-party modules

**Bash:**
- Use standard utilities (awk, sed, grep)
- Avoid requiring extra packages

### 5. Secure Data Handling

**Don't:**
```powershell
# BAD: Exposing sensitive data
$password = "secret123"
```

**Do:** read the secret from a file only the agent's account can read, kept
outside the scripts directory:
```powershell
# GOOD: C:\ProgramData\Agent\Secrets\app.txt, readable by SYSTEM and Administrators only
$password = Get-Content "C:\ProgramData\Agent\Secrets\app.txt" -Raw
```

`Get-Credential` prompts for input, and a script the agent runs has no one to
answer it.

---

## Example Scripts

### Windows (PowerShell)

#### 1. Get Windows Updates Status

```powershell
# Get-WindowsUpdates.ps1
# Returns pending Windows updates

try {
    $updateSession = New-Object -ComObject Microsoft.Update.Session
    $updateSearcher = $updateSession.CreateUpdateSearcher()
    
    # Search for updates not installed
    $searchResult = $updateSearcher.Search("IsInstalled=0 and IsHidden=0")
    
    $updates = @($searchResult.Updates | ForEach-Object {
        @{
            title = $_.Title
            description = $_.Description
            isDownloaded = $_.IsDownloaded
            severity = $_.MsrcSeverity
            rebootRequired = $_.RebootRequired
        }
    })
    
    $result = @{
        status = "success"
        update_count = $searchResult.Updates.Count
        updates = $updates
        last_check = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update" -ErrorAction SilentlyContinue).AULastDetectionTime
    }
    
    $result | ConvertTo-Json -Compress
}
catch {
    @{
        status = "error"
        error = $_.Exception.Message
    } | ConvertTo-Json -Compress
    exit 1
}
```

#### 2. Check IIS Application Pools

```powershell
# Get-IISAppPools.ps1
# Returns IIS application pool status

Import-Module WebAdministration -ErrorAction Stop

try {
    $pools = Get-ChildItem IIS:\AppPools | Select-Object name, state, @{
        Name="ProcessModel"
        Expression={$_.processModel.userName}
    }
    
    $result = @{
        status = "success"
        pools = @($pools | ForEach-Object {
            @{
                name = $_.name
                state = $_.state.ToString()
                identity = $_.ProcessModel
            }
        })
    }
    
    $result | ConvertTo-Json -Compress
}
catch {
    @{
        status = "error"
        error = $_.Exception.Message
    } | ConvertTo-Json -Compress
    exit 1
}
```

#### 3. SQL Server Database Sizes

```powershell
# Get-SQLDatabaseSizes.ps1
# Returns database sizes for SQL Server

# The agent passes no arguments. For another instance, copy the script.
$ServerInstance = "localhost"

try {
    $query = @"
SELECT 
    name AS database_name,
    (size * 8 / 1024) AS size_mb,
    (CAST(FILEPROPERTY(name, 'SpaceUsed') AS int) * 8 / 1024) AS used_mb
FROM sys.master_files
WHERE type = 0
ORDER BY size DESC
"@
    
    $databases = Invoke-Sqlcmd -ServerInstance $ServerInstance -Query $query -ErrorAction Stop
    
    $result = @{
        status = "success"
        server = $ServerInstance
        databases = @($databases | ForEach-Object {
            @{
                name = $_.database_name
                size_mb = $_.size_mb
                used_mb = $_.used_mb
                free_mb = $_.size_mb - $_.used_mb
            }
        })
    }
    
    $result | ConvertTo-Json -Compress
}
catch {
    @{
        status = "error"
        error = $_.Exception.Message
    } | ConvertTo-Json -Compress
    exit 1
}
```

---

### Linux (Bash)

#### 1. Check Docker Containers

```bash
#!/bin/bash
# get-docker-status.sh
# Returns Docker container status

if ! command -v docker &> /dev/null; then
    echo '{"status":"error","error":"Docker not installed"}'
    exit 1
fi

# Get container list
containers=$(docker ps --format '{"name":"{{.Names}}","status":"{{.Status}}","image":"{{.Image}}"}' 2>&1)

if [ $? -eq 0 ]; then
    # Wrap in array
    echo "{\"status\":\"success\",\"containers\":[${containers//$'\n'/,}]}"
else
    jq -cn --arg r "$containers" '{status: "error", error: $r}'
    exit 1
fi
```

#### 2. Check Certificate Expiration

```bash
#!/bin/bash
# check-ssl-certificates.sh
# Check SSL certificate expiration dates

cert_dir="/etc/ssl/certs"
results="["

first=true
for cert in "$cert_dir"/*.crt; do
    [ -f "$cert" ] || continue
    
    # Get expiration date
    exp_date=$(openssl x509 -in "$cert" -noout -enddate 2>/dev/null | cut -d= -f2)
    
    if [ -n "$exp_date" ]; then
        exp_epoch=$(date -d "$exp_date" +%s 2>/dev/null)
        now_epoch=$(date +%s)
        days_left=$(( ($exp_epoch - $now_epoch) / 86400 ))
        
        [ "$first" = false ] && results+=","
        first=false
        
        results+="{\"file\":\"$(basename "$cert")\",\"expires\":\"$exp_date\",\"days_left\":$days_left}"
    fi
done

results+="]"

echo "{\"status\":\"success\",\"certificates\":$results}"
```

#### 3. PostgreSQL Database Statistics

```bash
#!/bin/bash
# get-postgres-stats.sh
# Get PostgreSQL database statistics

# The agent passes no arguments. For another database, copy the script.
DB_NAME="postgres"
DB_USER="postgres"

query="SELECT 
    datname as database,
    pg_size_pretty(pg_database_size(datname)) as size,
    numbackends as connections
FROM pg_stat_database 
WHERE datname NOT IN ('template0', 'template1');"

if result=$(psql -U "$DB_USER" -d "$DB_NAME" -t -A -F'|' -c "$query" 2>&1); then
    # Convert psql output to JSON
    echo -n '{"status":"success","databases":['
    # psql -t prints no header, so every line is a database
    echo "$result" | awk -F'|' 'NF{printf "%s{\"name\":\"%s\",\"size\":\"%s\",\"connections\":%d}", (n++?",":""), $1, $2, $3}'
    echo ']}'
else
    jq -cn --arg r "$result" '{status: "error", error: $r}'
    exit 1
fi
```

---

### FreeBSD (Shell)

#### 1. ZFS Pool Health

```sh
#!/bin/sh
# get-zfs-health.sh
# Check ZFS pool health

pools=$(zpool list -H -o name 2>&1)

if [ $? -ne 0 ]; then
    jq -cn --arg r "$pools" '{status: "error", error: $r}'
    exit 1
fi

echo -n '{"status":"success","pools":['

first=true
for pool in $pools; do
    health=$(zpool list -H -o health "$pool")
    size=$(zpool list -H -o size "$pool")
    used=$(zpool list -H -o allocated "$pool")
    free=$(zpool list -H -o free "$pool")
    cap=$(zpool list -H -o capacity "$pool")
    
    [ "$first" = "false" ] && echo -n ","
    first=false
    
    echo -n "{\"name\":\"$pool\",\"health\":\"$health\",\"size\":\"$size\",\"used\":\"$used\",\"free\":\"$free\",\"capacity\":\"$cap\"}"
done

echo ']}'
```

#### 2. Jail Status

```sh
#!/bin/sh
# get-jail-status.sh
# Get FreeBSD jail status

if ! command -v jls >/dev/null 2>&1; then
    echo '{"status":"error","error":"jls command not found"}'
    exit 1
fi

jails=$(jls -h jid name host.hostname ip4.addr 2>&1)

if [ $? -eq 0 ]; then
    echo -n '{"status":"success","jails":['
    
    echo "$jails" | tail -n +2 | awk '{
        printf "%s{\"jid\":%d,\"name\":\"%s\",\"hostname\":\"%s\",\"ip\":\"%s\"}", 
            (NR>1?",":""), $1, $2, $3, $4
    }'
    
    echo ']}'
else
    jq -cn --arg r "$jails" '{status: "error", error: $r}'
    exit 1
fi
```

---

## Testing Scripts

### Local Testing

**Windows:**
```powershell
# Test script directly
powershell.exe -ExecutionPolicy Bypass -File "C:\ProgramData\Agent\Scripts\Get-WindowsUpdates.ps1"

# Parse JSON
$result = & "C:\ProgramData\Agent\Scripts\Get-WindowsUpdates.ps1" | ConvertFrom-Json
$result.status
```

**Linux/FreeBSD:**
```bash
# Test script directly
/opt/agent/scripts/get-docker-status.sh

# Parse JSON
/opt/agent/scripts/get-docker-status.sh | jq .
```

### Remote Testing via NATS

```bash
# Execute script remotely
nats request "agents.device-123.cmd.exec" '{
  "command": "Get-WindowsUpdates.ps1"
}'

# Expected response. Output that is valid JSON arrives as JSON, not as a
# string; anything else arrives as a string.
# {
#   "status": "success",
#   "command": "Get-WindowsUpdates.ps1",
#   "output": {"status": "success", "update_count": 5, ...},
#   "exit_code": 0,
#   "ts": "2026-09-24T10:00:00Z"
# }
```

A script that exits non-zero still returns everything it printed, stderr
included, so you can see why it failed:

```json
{
  "status": "error",
  "command": "check-backup.sh",
  "output": "checking /backup\nSTDERR:\nno such file: /backup/latest\n",
  "exit_code": 2,
  "error": "command exited with code 2",
  "ts": "2026-09-24T10:00:00Z"
}
```

`exit_code` is present exactly when the command ran. If it's absent, the
command never started: it was refused, couldn't be found, or was killed by
`commands.timeout`. A timed-out command still returns whatever it printed
before it was killed.

A reply must fit in one NATS message, 1 MB by default (`max_payload` on the
server). Longer output keeps its start and its end, with
`[output truncated: … bytes shown]` between them. Shortened output is always a
string, so a script that prints JSON should stay well under the limit.

---

## Security Considerations

### 1. Input Validation

Scripts take no arguments, so a caller cannot hand one anything. The risk is
in what a script reads: a file, an environment variable, another command's
output. Never run what it reads as code:
```powershell
# BAD: a file's contents become code
Invoke-Expression (Get-Content "C:\Temp\task.txt" -Raw)

# GOOD: a file's contents are data, checked before use
$name = (Get-Content "C:\ProgramData\Agent\service-name.txt" -Raw).Trim()
if ($name -match '^[a-zA-Z0-9_-]+$') {
    Get-Service $name
}
```

### 2. Who Can Write the Scripts Directory

Anyone who can put a file in `commands.scripts_directory` can have the agent
run it as root or LocalSystem. Script signing does not help: the agent starts
PowerShell with `-ExecutionPolicy Bypass`, so Windows does not check
signatures on agent scripts. Control who can write the directory instead:

**Windows:** SYSTEM and Administrators only
```powershell
icacls "C:\ProgramData\Agent\Scripts" /inheritance:r /grant:r "SYSTEM:(OI)(CI)F" "Administrators:(OI)(CI)F"
```

**Linux and FreeBSD:** owned by root, writable by root only
```bash
sudo chown -R root:root /opt/agent/scripts   # root:wheel on FreeBSD
sudo chmod -R go-w /opt/agent/scripts
```

### 3. Least Privilege

Run scripts with minimum required permissions:

**Linux:**
```bash
# If possible, use sudo for specific commands only
sudo systemctl status nginx
# Instead of running entire script as root
```

---

## Common Patterns

### 1. Timestamp

**PowerShell:**
```powershell
$timestamp = Get-Date -Format "yyyy-MM-ddTHH:mm:ssZ"
```

**Bash:**
```bash
timestamp=$(date -u +"%Y-%m-%dT%H:%M:%SZ")
```

### 2. Error Handling

**PowerShell:**
```powershell
$ErrorActionPreference = "Stop"
try {
    # Your code
}
catch {
    @{status="error"; error=$_.Exception.Message} | ConvertTo-Json -Compress
    exit 1
}
```

**Bash:**
```bash
set -e  # Exit on error
fail() { jq -cn --arg l "$1" '{status: "error", error: ("Script failed at line " + $l)}'; }
trap 'fail $LINENO' ERR
```

### 3. Logging

**PowerShell:**
```powershell
# Log to file
$logFile = "C:\ProgramData\Agent\Scripts\script.log"
"$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss') - Script started" | Out-File -Append $logFile
```

**Bash:**
```bash
# Log to syslog
logger -t agent-script "Script execution started"
```

---

## Script Library Structure

Organize scripts by category in your own repository. The agent runs only a file
directly inside `commands.scripts_directory`, requested by its bare filename,
so deploy the files flat — a script left in a subdirectory cannot be run:

```
scripts/
├── monitoring/
│   ├── check-services.ps1
│   ├── check-ports.sh
│   └── check-certificates.sh
│
├── maintenance/
│   ├── cleanup-logs.ps1
│   ├── restart-services.ps1
│   └── update-packages.sh
│
├── inventory/
│   ├── get-installed-software.ps1
│   ├── get-hardware-info.sh
│   └── scan-network.ps1
│
├── backup/
│   ├── verify-backups.ps1
│   └── test-restore.sh
│
└── security/
    ├── audit-users.ps1
    ├── check-firewall.sh
    └── scan-vulnerabilities.sh
```

---

## Debugging

### Enable Verbose Output

**PowerShell:**
```powershell
$VerbosePreference = "Continue"
Write-Verbose "Checking service status..."
```

**Bash:**
```bash
set -x  # Enable debug mode: the trace goes to stderr
echo "Checking service status..." >&2
```

### Check Agent Logs

**Windows:**
```powershell
Select-String -Path "C:\ProgramData\Agent\agent.log" -Pattern "exec"
```

**Linux/FreeBSD:**
```bash
grep exec /var/log/agent/agent.log
```

---

## Performance Tips

1. **Use native tools**: Avoid spawning extra processes
2. **Filter early**: Don't retrieve all data then filter
3. **Limit output**: Return only what's needed
4. **Cache results**: If data doesn't change often
5. **Async operations**: Use background jobs carefully

---

## Next Steps

- **[Architecture](architecture.md)** - Understand how scripts fit in

---

**Share your scripts!** Contribute to the community script library on [GitHub](https://github.com/stone-age-io/agent/discussions)
