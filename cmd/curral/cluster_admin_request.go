package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The operator image owns the inventory schema, bounds and Kubernetes client.
// Use its validators in isolated Python. No caller input becomes source code.
const adminRequestScript = `
import fcntl, json, os, stat, sys, tempfile
from pathlib import Path

namespace, prefix, name, request, mode = sys.argv[1:]
if (os.environ.get("ADMIN_REQUESTS") != "v1" or os.environ.get("HOLD") != "false"
        or os.environ.get("NAMESPACE") != namespace or name not in ("interactive", "batch")
        or prefix not in ("curral-0", "curral-1") or mode not in ("plan", "apply")):
    sys.exit(1)

sys.path.insert(0, "/app")
from controller import Inventory, KubeAPI, read_pools
pools = read_pools(json.loads(os.environ["POOLS"]))
pool = pools[name]
if any(w != f"{prefix}-{name}-{i}" for i, w in enumerate(pool.workers)):
    sys.exit(1)
root = Path("/inventory")
inventory = Inventory(root / "workers.json", pools, namespace, os.environ["CLUSTER_DOMAIN"])
path = root / (name + ".desired")
# Serialize CLI requests without touching the controller's inventory or drain markers.
lock = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
generation, counts = inventory.load()
size = counts[name]
invalid = False
try:
    current = inventory.desired(name)
except ValueError:
    # Keep the operator's bounded, no-follow read. Only a malformed regular
    # file can be cleared, and only by an explicit return to auto.
    if not stat.S_ISREG(path.lstat().st_mode):
        sys.exit(1)
    if request != "auto":
        print('{"error":"invalid"}')
        sys.exit(0)
    current = None
    invalid = True
if request == "drain":
    if (current not in (None, size) or KubeAPI(namespace).get_scale(prefix + "-" + name)[0] != size
            or inventory.load()[0] != generation):
        print('{"error":"pending"}')
        sys.exit(0)
    target = size - 1
else:
    target = None if request == "auto" else int(request)
if target is not None and not pool.floor <= target <= pool.maximum:
    print('{"error":"bounds"}')
    sys.exit(0)
if mode == "apply":
    if target is None:
        path.unlink(missing_ok=True)
    else:
        with tempfile.NamedTemporaryFile(dir=root, mode="w", delete=False) as draft:
            temp = Path(draft.name)
            try:
                draft.write(str(target))
                draft.flush()
                os.fsync(draft.fileno())
                draft.close()
                temp.replace(path)
            finally:
                temp.unlink(missing_ok=True)
    if inventory.desired(name) != target:
        sys.exit(1)
print(json.dumps(dict(size=size, current=current or 0, invalid=invalid, target=target or 0,
                      floor=pool.floor, maximum=pool.maximum)))
`

func (a clusterAdmin) request(ctx context.Context) error {
	mode := "plan"
	if a.apply {
		mode = "apply"
	}
	data, err := a.read(ctx, "exec", a.pod(), "-c", "operator", "--", "python3", "-IB", "-c", adminRequestScript, a.namespace, strings.TrimSuffix(a.gateway, "-gateway"), a.class, a.replicas, mode)
	var r struct {
		Error                                 string
		Invalid                               bool
		Size, Current, Target, Floor, Maximum int
	}
	if err != nil || json.Unmarshal(data, &r) != nil {
		return errors.New("operator request unconfirmed, check exec access, ADMIN_REQUESTS=v1 and HOLD=false, then preview before retrying")
	}
	switch r.Error {
	case "invalid":
		return errors.New("previous_target=invalid, recover with scale --replicas auto --apply")
	case "pending":
		return errors.New("drain refused while another target or scale is pending")
	case "bounds":
		return errors.New("requested target outside operator bounds (minimum plus warm through maximum)")
	}
	valid := func(n int) bool { return n >= r.Floor && n <= r.Maximum }
	if r.Error != "" || r.Floor < 1 || r.Maximum > 1024 || !valid(r.Size) || (r.Current != 0 && !valid(r.Current)) || (r.Target != 0 && !valid(r.Target)) || (a.replicas == "drain" && (r.Target != r.Size-1 || r.Target == 0)) || (a.replicas != "drain" && adminTarget(r.Target) != a.replicas) {
		return errors.New("unexpected operator response, preview before retrying")
	}
	previous := adminTarget(r.Current)
	if r.Invalid {
		if a.replicas != "auto" || r.Current != 0 {
			return errors.New("unexpected invalid target response")
		}
		previous = "invalid"
	}
	status := "preview only"
	if a.apply {
		status = "request recorded, reconciliation asynchronous"
	}
	fmt.Fprintf(a.out, "gateway=%s class=%s inventory=%d previous_target=%s target=%s floor=%d max=%d (%s)\n", a.gateway, a.class, r.Size, previous, adminTarget(r.Target), r.Floor, r.Maximum, status)
	return nil
}
func adminTarget(n int) string {
	if n == 0 {
		return "auto"
	}
	return strconv.Itoa(n)
}
