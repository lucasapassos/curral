package server

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/gateway"
)

// WorkloadPrincipals binds authenticated owners on shared gateways.
type WorkloadPrincipals struct {
	Dashboard, ETL, Agent []string
}

// Bindings returns nil for legacy admission. A non-nil empty map still
// selects the default workload class for all owners.
func (w WorkloadPrincipals) Bindings(a gateway.Admission, interactive []string) (map[string]gateway.Class, error) {
	if !a.WorkloadMode() && len(w.Dashboard) == 0 && len(w.ETL) == 0 && len(w.Agent) == 0 {
		return nil, nil
	}
	if len(interactive) > 0 || len(a.Pools) > 0 || a.InteractiveSlots != 0 || a.BatchSlots != 0 {
		return nil, errors.New("workload classes cannot be combined with interactive principals, legacy reservations or dedicated pools")
	}
	bindings := make(map[string]gateway.Class)
	for _, group := range []struct {
		class      gateway.Class
		slots      int
		principals []string
	}{
		{gateway.Dashboard, a.DashboardSlots, w.Dashboard},
		{gateway.ETL, a.ETLSlots, w.ETL},
		{gateway.Agent, a.AgentSlots, w.Agent},
	} {
		if group.slots > 0 && len(group.principals) == 0 {
			return nil, fmt.Errorf("--%s-slots requires at least one --%s-principal", group.class, group.class)
		}
		for _, key := range group.principals {
			method, name, _ := strings.Cut(key, ":")
			if (method != auth.MethodBasic && method != auth.MethodAPIKey) || name == "" || name != strings.TrimSpace(name) ||
				!utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) ||
				(method == auth.MethodBasic && strings.Contains(name, ":")) || bindings[key] != "" {
				return nil, fmt.Errorf("--%s-principal requires basic:NAME or api_key:NAME entries unique across all workloads", group.class)
			}
			bindings[key] = group.class
		}
	}
	return bindings, nil
}
