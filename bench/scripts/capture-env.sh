#!/usr/bin/env bash
# Writes a description of the benchmark machine to the file given as $1.
# Linux is the primary target. Windows is supported through Git Bash (MSYS),
# where the values come from PowerShell CIM queries.
#
# Usage: bench/scripts/capture-env.sh OUTFILE [DATA_DIR]
#   DATA_DIR is the directory benchmarks write to; its disk and filesystem are
#   recorded. Defaults to $BENCH_DATA_DIR, then the system temp directory.
set -uo pipefail

out=${1:?usage: capture-env.sh OUTFILE [DATA_DIR]}
data_dir=${2:-${BENCH_DATA_DIR:-${TMPDIR:-${TMP:-/tmp}}}}
repo=$(git rev-parse --show-toplevel 2>/dev/null || pwd)

{
  echo "# penguin-db benchmark environment"
  echo "captured_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "git_commit: $(git -C "$repo" rev-parse HEAD 2>/dev/null)"
  echo "git_branch: $(git -C "$repo" rev-parse --abbrev-ref HEAD 2>/dev/null)"
  if [ -n "$(git -C "$repo" status --porcelain -- . ':(exclude)bench/results' 2>/dev/null)" ]; then
    echo "git_dirty: yes (uncommitted changes present; numbers may not match the commit)"
  else
    echo "git_dirty: no"
  fi
  echo "go_version: $(go version 2>/dev/null)"
  echo "gomaxprocs_env: ${GOMAXPROCS:-unset}"
  # The path itself is not recorded: it usually holds the user name. The disk
  # and filesystem lines below describe where the data went.
  if [ -n "${BENCH_DATA_DIR:-}" ]; then
    echo "data_dir: set by BENCH_DATA_DIR"
  else
    echo "data_dir: system temp directory (BENCH_DATA_DIR unset)"
  fi

  case "$(uname -s)" in
  Linux)
    echo "os: $(. /etc/os-release 2>/dev/null; echo "${PRETTY_NAME:-unknown}")"
    echo "kernel: $(uname -r)"
    echo "cpu_model: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ //')"
    echo "cpu_logical: $(nproc --all)"
    echo "cpu_cores_per_socket: $(lscpu 2>/dev/null | awk -F: '/^Core\(s\) per socket/ {gsub(/ /,"",$2); print $2}')"
    echo "cpu_sockets: $(lscpu 2>/dev/null | awk -F: '/^Socket\(s\)/ {gsub(/ /,"",$2); print $2}')"
    if ls /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor >/dev/null 2>&1; then
      echo "cpu_governor: $(cat /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor | sort | uniq -c | xargs)"
    else
      echo "cpu_governor: unavailable (no cpufreq in sysfs)"
    fi
    echo "cpu_boost: $(cat /sys/devices/system/cpu/cpufreq/boost 2>/dev/null || echo unavailable)"
    echo "mem_total: $(awk '/MemTotal/ {printf "%.1f GiB", $2/1048576}' /proc/meminfo)"
    echo "loadavg: $(cat /proc/loadavg)"
    src=$(df --output=source "$data_dir" 2>/dev/null | tail -1)
    echo "data_device: $src"
    echo "data_fs: $(findmnt -no FSTYPE,OPTIONS -T "$data_dir" 2>/dev/null)"
    echo "data_disk_model: $(lsblk -sno NAME,MODEL,TRAN,ROTA "$src" 2>/dev/null | awk 'NF>1' | tail -1 | xargs)"
    if [ -r /sys/class/power_supply/AC/online ]; then
      echo "on_ac_power: $(cat /sys/class/power_supply/AC/online)"
    fi
    echo "page_cache: warm unless a run says otherwise; drop with 'sync; echo 3 | sudo tee /proc/sys/vm/drop_caches'"
    echo "clock: Go monotonic clock (vDSO, ns resolution)"
    ;;
  MINGW* | MSYS* | CYGWIN*)
    drive=$(cygpath -w "$data_dir" 2>/dev/null | cut -c1)
    powershell.exe -NoProfile -NonInteractive -Command "
      \$ErrorActionPreference = 'SilentlyContinue'
      \$os = Get-CimInstance Win32_OperatingSystem
      \$cpu = Get-CimInstance Win32_Processor | Select-Object -First 1
      \$cs = Get-CimInstance Win32_ComputerSystem
      'os: ' + \$os.Caption + ' ' + \$os.Version + ' (build ' + \$os.BuildNumber + ')'
      'kernel: Windows NT ' + \$os.Version
      'cpu_model: ' + \$cpu.Name.Trim()
      'cpu_cores: ' + \$cpu.NumberOfCores
      'cpu_logical: ' + \$cpu.NumberOfLogicalProcessors
      'cpu_max_mhz: ' + \$cpu.MaxClockSpeed + ' current_mhz: ' + \$cpu.CurrentClockSpeed
      'cpu_governor: not applicable on Windows; active power plan: ' + ((powercfg /getactivescheme) -replace '^.*\(','(')
      'mem_total: ' + [math]::Round(\$cs.TotalPhysicalMemory / 1GB, 1) + ' GiB'
      \$part = Get-Partition -DriveLetter '$drive'
      \$disk = \$part | Get-Disk
      \$vol = Get-Volume -DriveLetter '$drive'
      'data_drive: $drive'
      'data_fs: ' + \$vol.FileSystem
      'data_disk_model: ' + \$disk.FriendlyName + ' (' + \$disk.BusType + ')'
      \$bat = Get-CimInstance Win32_Battery
      if (\$bat) { 'on_ac_power: ' + (\$bat.BatteryStatus -eq 2) + ' (battery status ' + \$bat.BatteryStatus + ', charge ' + \$bat.EstimatedChargeRemaining + '%)' }
      \$mp = Get-MpComputerStatus
      if (\$mp) { 'defender_realtime_protection: ' + \$mp.RealTimeProtectionEnabled }
    " | tr -d '\r'
    echo "page_cache: warm; Windows has no unprivileged way to drop the standby list, so cold-cache runs are not possible here"
    echo "clock: Go monotonic clock steps about 0.5 ms on Windows; per-op latencies use QueryPerformanceCounter (bench/internal/latency)"
    ;;
  Darwin)
    echo "os: macOS $(sw_vers -productVersion)"
    echo "kernel: $(uname -r)"
    echo "cpu_model: $(sysctl -n machdep.cpu.brand_string)"
    echo "cpu_logical: $(sysctl -n hw.logicalcpu)"
    echo "mem_total: $(( $(sysctl -n hw.memsize) / 1073741824 )) GiB"
    echo "data_fs: $(df -T "$data_dir" 2>/dev/null | tail -1)"
    ;;
  *)
    echo "os: $(uname -a) (unrecognised; fill in by hand)"
    ;;
  esac
} >"$out"

echo "environment written to $out"
