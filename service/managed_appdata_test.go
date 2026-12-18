package service

import "testing"

func TestParentBindDigest(t *testing.T) {
	first := ParentBind{Service: "web", Target: "/data", Propagation: "rprivate", Recursive: "enabled", PotentialWrite: true}
	second := ParentBind{Service: "worker", Target: "/data", ReadOnly: true, Propagation: "rprivate", Recursive: "readonly"}
	baseline := parentBindDigest("app", 1, []ParentBind{first, second})
	if got := parentBindDigest("app", 1, []ParentBind{second, first}); got != baseline {
		t.Fatal("service order changed approval")
	}
	if parentBindDigest("other", 1, []ParentBind{first, second}) == baseline || parentBindDigest("app", 2, []ParentBind{first, second}) == baseline {
		t.Fatal("approval reused for another project or storage generation")
	}
	changed := second
	changed.ReadOnly = false
	changed.PotentialWrite = true
	if parentBindDigest("app", 1, []ParentBind{first, changed}) == baseline {
		t.Fatal("approval reused for changed access")
	}
	changed = second
	changed.Target = "/new-data"
	if parentBindDigest("app", 1, []ParentBind{first, changed}) == baseline {
		t.Fatal("approval reused for changed destination")
	}
	if parentBindDigest("app", 1, []ParentBind{first}) == baseline {
		t.Fatal("approval reused for changed bind set")
	}
}
