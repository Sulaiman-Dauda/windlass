package local

import (
	"encoding/json"
	"strings"

	"github.com/windlass-dev/windlass/internal/agent"
)

// The settings the compose policy check reads are parsed apart from
// composeConfig and each on its own, with errors ignored. A shape this code
// does not expect then loses one warning instead of failing compose config,
// and with it the deployment.

// readHostAccess reads each service's raw settings and which top-level
// networks are internal.
func readHostAccess(data []byte) (services map[string]map[string]json.RawMessage, internal map[string]bool) {
	var raw struct {
		Services map[string]map[string]json.RawMessage `json:"services"`
		Networks map[string]map[string]json.RawMessage `json:"networks"`
	}
	_ = json.Unmarshal(data, &raw)
	internal = map[string]bool{}
	for key, n := range raw.Networks {
		var v bool
		if json.Unmarshal(n["internal"], &v) == nil {
			internal[key] = v
		}
	}
	return raw.Services, internal
}

// hostAccess fills the settings that give a service more of the host than
// Docker's defaults, and its build args.
func hostAccess(rs *agent.ResolvedService, fields map[string]json.RawMessage, build json.RawMessage) {
	decode := func(key string, v any) {
		if data, ok := fields[key]; ok {
			_ = json.Unmarshal(data, v)
		}
	}
	decode("privileged", &rs.Privileged)
	decode("cap_add", &rs.CapAdd)
	decode("pid", &rs.Pid)
	decode("ipc", &rs.Ipc)
	decode("userns_mode", &rs.UsernsMode)
	decode("security_opt", &rs.SecurityOpt)
	// Compose prints devices as objects; older releases printed the short
	// "host:container[:permissions]" strings.
	var devices []json.RawMessage
	decode("devices", &devices)
	for _, d := range devices {
		var short string
		var long struct {
			Source string `json:"source"`
		}
		switch {
		case json.Unmarshal(d, &short) == nil:
			rs.Devices = append(rs.Devices, strings.SplitN(short, ":", 2)[0])
		case json.Unmarshal(d, &long) == nil && long.Source != "":
			rs.Devices = append(rs.Devices, long.Source)
		}
	}
	// A build arg without a value is null; Compose takes it from the
	// environment, so there is nothing in the file to read.
	var b struct {
		Args map[string]*string `json:"args"`
	}
	if json.Unmarshal(build, &b) == nil {
		for key, value := range b.Args {
			if value == nil {
				continue
			}
			if rs.BuildArgs == nil {
				rs.BuildArgs = map[string]string{}
			}
			rs.BuildArgs[key] = *value
		}
	}
}
