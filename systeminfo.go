package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// systemInfo is the read-only host summary shown on the System page.
// Values that cannot be read are left empty and hidden by the template.
type systemInfo struct {
	Hostname     string
	OS           string
	Architecture string
	Uptime       string
	CPULoad      string
	Memory       string
	Storage      string
	Temperature  string
	Interface    string
	IPAddress    string
	Gateway      string
}

// Paths are variables so tests can point them at fixtures.
var (
	systemOSRelease   = "/etc/os-release"
	systemProcDir     = "/proc"
	systemThermalZone = "/sys/class/thermal/thermal_zone0/temp"
	systemStoragePath = "/var/lib/ringmeow"
)

func readSystemInfo() systemInfo {
	info := systemInfo{Architecture: architectureName(runtime.GOARCH)}
	info.Hostname, _ = os.Hostname()
	info.OS = osPrettyName(systemOSRelease)
	if data, err := os.ReadFile(systemProcDir + "/uptime"); err == nil {
		if fields := strings.Fields(string(data)); len(fields) > 0 {
			if seconds, err := strconv.ParseFloat(fields[0], 64); err == nil {
				info.Uptime = formatUptime(time.Duration(seconds) * time.Second)
			}
		}
	}
	if data, err := os.ReadFile(systemProcDir + "/loadavg"); err == nil {
		if fields := strings.Fields(string(data)); len(fields) >= 3 {
			info.CPULoad = fmt.Sprintf("%s, %s, %s (1, 5, 15 min) on %d cores", fields[0], fields[1], fields[2], runtime.NumCPU())
		}
	}
	info.Memory = memoryUsage(systemProcDir + "/meminfo")
	var fs syscall.Statfs_t
	if syscall.Statfs(systemStoragePath, &fs) == nil && fs.Blocks > 0 {
		total := fs.Blocks * uint64(fs.Bsize) // #nosec G115 -- block size is always positive
		free := fs.Bavail * uint64(fs.Bsize)  // #nosec G115 -- block size is always positive
		info.Storage = usage(total-free, total)
	}
	if data, err := os.ReadFile(systemThermalZone); err == nil {
		if milli, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && milli > 0 && milli < 150000 {
			info.Temperature = fmt.Sprintf("%.1f °C", float64(milli)/1000)
		}
	}
	info.Interface, info.Gateway = defaultRoute(systemProcDir + "/net/route")
	if info.Interface != "" {
		if iface, err := net.InterfaceByName(info.Interface); err == nil {
			if addrs, err := iface.Addrs(); err == nil {
				for _, addr := range addrs {
					if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
						info.IPAddress = ipnet.IP.String()
						break
					}
				}
			}
		}
	}
	return info
}

func architectureName(arch string) string {
	switch arch {
	case "amd64":
		return "64-bit Intel or AMD (amd64)"
	case "arm64":
		return "64-bit ARM, such as Raspberry Pi (arm64)"
	}
	return arch
}

func osPrettyName(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted
			}
			return strings.Trim(value, `"'`)
		}
	}
	return ""
}

func formatUptime(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	if days > 0 {
		return plural(days, "day") + ", " + plural(hours, "hour")
	}
	if hours > 0 {
		return plural(hours, "hour") + ", " + plural(minutes, "minute")
	}
	return plural(minutes, "minute")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

func memoryUsage(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	values := map[string]uint64{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 {
			if value, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				values[strings.TrimSuffix(fields[0], ":")] = value * 1024
			}
		}
	}
	total, available := values["MemTotal"], values["MemAvailable"]
	if total == 0 || available > total {
		return ""
	}
	return usage(total-available, total)
}

func usage(used, total uint64) string {
	return fmt.Sprintf("%s of %s used (%d%%)", bytesText(used), bytesText(total), used*100/total)
}

func bytesText(n uint64) string {
	const gib = 1 << 30
	if n >= gib {
		return fmt.Sprintf("%.1f GB", float64(n)/gib)
	}
	return fmt.Sprintf("%d MB", n>>20)
}

// defaultRoute reads the IPv4 default route from /proc/net/route.
func defaultRoute(path string) (string, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		raw, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil {
			continue
		}
		gateway := net.IPv4(byte(raw), byte(raw>>8), byte(raw>>16), byte(raw>>24)) // #nosec G115 -- takes each byte of a 32-bit address on purpose
		return fields[0], gateway.String()
	}
	return "", ""
}

// Machine power requests are handed to the root-owned ringmeow-power.path unit.
// They live in the service's runtime folder, which systemd empties when the
// service stops and which is gone after a reboot, so a request is never kept
// for later. power-action checks the owner, age and exact contents again.
var powerRequestPath = "/run/ringmeow/power-request"

var powerUnitPath = "/lib/systemd/system/ringmeow-power.path"

// powerControlsAvailable reports whether this host can be shut down or restarted
// from the Dashboard: a normal systemd host with the power unit installed, not a
// container or WSL.
func powerControlsAvailable() bool {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	if _, err := os.Stat(powerUnitPath); err != nil {
		return false
	}
	if _, err := os.Stat("/run/systemd/container"); err == nil {
		return false
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return false
	}
	if data, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft") {
		return false
	}
	return true
}

func requestPower(action string) error {
	temp, err := os.CreateTemp(filepath.Dir(powerRequestPath), ".power-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err := temp.WriteString(action + "\n"); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), powerRequestPath)
}

// Replaced in tests.
var (
	powerAvailable = powerControlsAvailable
	powerRequest   = requestPower
)
