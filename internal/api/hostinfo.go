package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type opsCtx = context.Context

type temperature struct {
	Chip    string  `json:"chip"`
	Label   string  `json:"label"`
	Celsius float64 `json:"celsius"`
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readUptime(path string) float64 {
	f := strings.Fields(readTrim(path))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

// readTemps lee /sys/class/hwmon/hwmon*/temp*_input (miligrados). Vacío si no está montado.
func readTemps(dir string) []temperature {
	out := []temperature{}
	chips, _ := filepath.Glob(filepath.Join(dir, "hwmon*"))
	sort.Strings(chips)
	for _, chip := range chips {
		name := readTrim(filepath.Join(chip, "name"))
		inputs, _ := filepath.Glob(filepath.Join(chip, "temp*_input"))
		sort.Strings(inputs)
		for _, in := range inputs {
			raw, err := strconv.ParseFloat(readTrim(in), 64)
			if err != nil {
				continue
			}
			label := readTrim(strings.TrimSuffix(in, "_input") + "_label")
			if label == "" {
				label = strings.TrimSuffix(filepath.Base(in), "_input")
			}
			out = append(out, temperature{Chip: name, Label: label, Celsius: raw / 1000})
		}
	}
	return out
}

func (s *Server) hostInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"uptimeSeconds": int64(readUptime("/proc/uptime")),
		"temperatures":  readTemps(s.HwmonDir),
		"power":         nil,
	})
}
