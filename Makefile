LAB_ACTIONS := tools up seed profile deploy status smoke quorum failures gateway-recovery node-loss partition pressure matrix capacity burst-replay recurring peer ha admin coordination benchmark burst service arrivals manual stability storage data observe certificates access upgrade recovery chaos uninstall reinstall report down
LAB_TARGETS := $(addprefix lab-,$(LAB_ACTIONS))

.PHONY: help $(LAB_TARGETS)
help:
	@echo "Local deployment rehearsal (see deploy/lab/README.md)"
	@echo "$(LAB_TARGETS)"

# Serialize targets in a single invocation even when MAKEFLAGS contains -j.
.NOTPARALLEL:
$(LAB_TARGETS):
	@python3 -B -u deploy/lab/lab.py $(@:lab-%=%)
