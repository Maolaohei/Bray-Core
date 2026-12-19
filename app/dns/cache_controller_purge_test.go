package dns

import (
	"testing"

	"github.com/xtls/xray-core/common/netmon"
)

func TestCacheControllerPurge(t *testing.T) {
	c := NewCacheController("test", false, false, 0)
	defer c.Close()

	c.ips["example.com"] = &record{}
	if len(c.ips) != 1 {
		t.Fatal("test setup failed")
	}
	netmon.Notify()
	if len(c.ips) != 0 {
		t.Fatal("network change did not purge DNS cache")
	}
}
