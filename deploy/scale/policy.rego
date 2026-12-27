package curral

import rego.v1

default allow := false

allow if {
	"scale_reader" in input.roles
	input.statement_type == "SELECT"
	input.resolved
	input.tables == ["scale.main.samples"]
	count(input.targets) == 0
	count(input.functions) == 0
}
