# Who may write semantic documents when the policy does not define
# data.curral.docs_allow. Defining it there, even as false, replaces all of
# this. To change these rules, copy them into your policy as docs_allow.
package curral_default_docs

# Admins write any document.
allow if "admin" in input.roles

# Writers create documents, and change or delete the ones they wrote.
allow if {
	"docs_writer" in input.roles
	input.action == "create"
}

allow if {
	"docs_writer" in input.roles
	input.action in {"update", "delete"}
	input.author_matches
}
