package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	pb "github.com/clyso/ceph-api/api/gen/grpc/go"
	xctx "github.com/clyso/ceph-api/pkg/ctx"
	"github.com/clyso/ceph-api/pkg/rados"
	"github.com/clyso/ceph-api/pkg/types"
	"github.com/clyso/ceph-api/pkg/user"
)

func TestNormalizeConfigDump(t *testing.T) {
	raw := []byte(`[
		{"section":"osd","name":"debug_osd","value":"1/5","level":"advanced"},
		{"section":"global","name":"mon_allow_pool_delete","value":false,"mask":"class:ssd"}
	]`)

	got, err := normalizeConfigDump(raw)
	if err != nil {
		t.Fatalf("normalizeConfigDump() error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("options len = %d, want 2", len(got))
	}
	if got[0].Section != "global" || got[0].Name != "mon_allow_pool_delete" || got[0].Value != "false" || got[0].GetMask() != "class:ssd" {
		t.Fatalf("first option = %+v", got[0])
	}
	if got[1].Section != "osd" || got[1].Name != "debug_osd" || got[1].Value != "1/5" || got[1].Level != "advanced" {
		t.Fatalf("second option = %+v", got[1])
	}
}

func TestDiffClusterConfig(t *testing.T) {
	current := []*pb.ClusterConfigOption{
		{Who: "global", Name: "same", Value: "1"},
		{Who: "global", Name: "changed", Value: "old"},
		{Who: "osd", Name: "removed", Value: "yes"},
	}
	desired := []*pb.ClusterConfigOption{
		{Who: "global", Name: "same", Value: "1"},
		{Who: "global", Name: "changed", Value: "new"},
		{Who: "mon", Name: "created", Value: "true"},
	}

	changes, err := diffClusterConfig(current, desired, true)
	if err != nil {
		t.Fatalf("diffClusterConfig() error = %v", err)
	}
	if got, want := len(changes), 4; got != want {
		t.Fatalf("changes len = %d, want %d", got, want)
	}
	assertChange(t, changes[0], pb.ClusterConfigChange_SET, "config-opt:update", "changed")
	assertChange(t, changes[1], pb.ClusterConfigChange_NOOP, "", "same")
	assertChange(t, changes[2], pb.ClusterConfigChange_SET, "config-opt:create", "created")
	assertChange(t, changes[3], pb.ClusterConfigChange_RM, "config-opt:delete", "removed")
}

func TestClusterConfigApplyDefaultsToDryRun(t *testing.T) {
	conn := &fakeConfigRadosConn{dump: []cephConfigDumpEntry{{Section: "global", Name: "foo", Value: json.RawMessage(`"old"`)}}}
	svc, err := rados.New(conn)
	if err != nil {
		t.Fatalf("rados.New() error = %v", err)
	}
	api := &clusterAPI{radosSvc: svc}

	resp, err := api.ApplyConfig(configCtx(user.PermRead, user.PermUpdate), &pb.ClusterConfigApplyRequest{
		Desired: []*pb.ClusterConfigOption{{Section: "global", Name: "foo", Value: "new"}},
	})
	if err != nil {
		t.Fatalf("ApplyConfig() error = %v", err)
	}
	if !resp.GetDryRun() {
		t.Fatal("DryRun = false, want true by default")
	}
	if len(conn.commands) != 1 || conn.commands[0] != "config dump" {
		t.Fatalf("commands = %v, want only config dump", conn.commands)
	}
	if len(conn.formats) != 1 || conn.formats[0] != "json-pretty" {
		t.Fatalf("formats = %v, want config dump json-pretty", conn.formats)
	}
}

func TestClusterConfigApplyExecutesSetAndRemove(t *testing.T) {
	conn := &fakeConfigRadosConn{dump: []cephConfigDumpEntry{
		{Section: "global", Name: "foo", Value: json.RawMessage(`"old"`)},
		{Section: "osd", Name: "remove_me", Value: json.RawMessage(`"1"`)},
	}}
	svc, err := rados.New(conn)
	if err != nil {
		t.Fatalf("rados.New() error = %v", err)
	}
	api := &clusterAPI{radosSvc: svc}
	dryRun := false

	resp, err := api.ApplyConfig(configCtx(user.PermRead, user.PermUpdate, user.PermDelete), &pb.ClusterConfigApplyRequest{
		Desired: []*pb.ClusterConfigOption{{Section: "global", Name: "foo", Value: "new"}},
		Prune:   true,
		DryRun:  &dryRun,
	})
	if err != nil {
		t.Fatalf("ApplyConfig() error = %v", err)
	}
	if resp.GetDryRun() {
		t.Fatal("DryRun = true, want false")
	}
	if got, want := conn.commands, []string{"config dump", "config set", "config rm"}; !equalStrings(got, want) {
		t.Fatalf("commands = %v, want %v", got, want)
	}
	if got, want := conn.whos, []string{"", "global", "osd"}; !equalStrings(got, want) {
		t.Fatalf("whos = %v, want %v", got, want)
	}
	if !resp.Changes[0].GetApplied() || !resp.Changes[1].GetApplied() {
		t.Fatalf("changes = %+v, want set and rm applied", resp.Changes)
	}
}

func TestClusterConfigApplyRequiresOperationPermissionsBeforeMutation(t *testing.T) {
	conn := &fakeConfigRadosConn{dump: []cephConfigDumpEntry{}}
	svc, err := rados.New(conn)
	if err != nil {
		t.Fatalf("rados.New() error = %v", err)
	}
	api := &clusterAPI{radosSvc: svc}
	dryRun := false

	_, err = api.ApplyConfig(configCtx(user.PermRead), &pb.ClusterConfigApplyRequest{
		Desired: []*pb.ClusterConfigOption{{Section: "global", Name: "new_option", Value: "1"}},
		DryRun:  &dryRun,
	})
	if !errors.Is(err, types.ErrAccessDenied) {
		t.Fatalf("ApplyConfig() error = %v, want access denied", err)
	}
	if got, want := conn.commands, []string{"config dump"}; !equalStrings(got, want) {
		t.Fatalf("commands = %v, want %v", got, want)
	}
}

func assertChange(t *testing.T, change *pb.ClusterConfigChange, op pb.ClusterConfigChange_Operation, permission, name string) {
	t.Helper()
	if change.GetOp() != op || change.GetPermissionRequired() != permission {
		t.Fatalf("change = %+v, want op %s permission %q", change, op.String(), permission)
	}
	option := change.GetDesired()
	if option == nil {
		option = change.GetCurrent()
	}
	if option.GetName() != name {
		t.Fatalf("change option name = %q, want %q", option.GetName(), name)
	}
}

func configCtx(perms ...user.Permission) context.Context {
	ctx := context.Background()
	ctx = xctx.SetUsername(ctx, "apikey:ak_test")
	ctx = xctx.SetAuthType(ctx, "api_key")
	ctx = xctx.SetAPIKeyID(ctx, "ak_test")
	permissions := map[string][]string{"config-opt": []string{}}
	for _, perm := range perms {
		permissions["config-opt"] = append(permissions["config-opt"], perm.String())
	}
	return xctx.SetPermissions(ctx, permissions)
}

type fakeConfigRadosConn struct {
	dump     []cephConfigDumpEntry
	commands []string
	formats  []string
	whos     []string
}

func (f *fakeConfigRadosConn) MonCommand(in []byte) ([]byte, string, error) {
	var req struct {
		Prefix string `json:"prefix"`
		Format string `json:"format"`
		Who    string `json:"who"`
	}
	if err := json.Unmarshal(in, &req); err != nil {
		return nil, "", err
	}
	f.commands = append(f.commands, req.Prefix)
	f.formats = append(f.formats, req.Format)
	f.whos = append(f.whos, req.Who)
	if req.Prefix == "config dump" {
		out, err := json.Marshal(f.dump)
		return out, "", err
	}
	return []byte(`{}`), "", nil
}

func (f *fakeConfigRadosConn) MonCommandWithInputBuffer(_ []byte, _ []byte) ([]byte, string, error) {
	return nil, "", errors.New("unexpected MonCommandWithInputBuffer")
}

func (f *fakeConfigRadosConn) MgrCommand(_ [][]byte) ([]byte, string, error) {
	return nil, "", errors.New("unexpected MgrCommand")
}

func (f *fakeConfigRadosConn) Shutdown() {}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
