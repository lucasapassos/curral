package curral

import rego.v1

default allow := false
default docs_allow := false

allow if {
    "reader" in input.roles
    grants := {"sales.main.orders"}
    input.statement_type == "SELECT"
    input.resolved
    input.hidden_remote_scans == 0
    count(input.targets) == 0
    count(input.functions) == 0
    every table in input.tables { table in grants }
}

limits := {"timeout": "30s", "max_concurrency": 1}
