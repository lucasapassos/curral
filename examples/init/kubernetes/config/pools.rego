package curral

import rego.v1

default pool := "batch"

pool := "interactive" if "reader" in input.roles
