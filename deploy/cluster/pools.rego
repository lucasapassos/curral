# Load alongside the authorization policy on the gateway and each worker.
# Configure --policy-pool-query=data.curral.pool on every process.
package curral

import rego.v1

default pool := "batch"

pool := "interactive" if {
	"interactive" in input.roles
}
