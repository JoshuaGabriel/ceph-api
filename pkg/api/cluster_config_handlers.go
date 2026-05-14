package api

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	pb "github.com/clyso/ceph-api/api/gen/grpc/go"
	xctx "github.com/clyso/ceph-api/pkg/ctx"
	"github.com/clyso/ceph-api/pkg/types"
	"github.com/clyso/ceph-api/pkg/user"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/emptypb"
)

type clusterConfigKey struct {
	Who  string
	Name string
	Mask string
}

type cephConfigDumpEntry struct {
	Who                string          `json:"who"`
	Section            string          `json:"section"`
	Name               string          `json:"name"`
	Value              json.RawMessage `json:"value"`
	Level              string          `json:"level"`
	CanUpdateAtRuntime *bool           `json:"can_update_at_runtime"`
	Mask               *string         `json:"mask"`
}

func (c *clusterAPI) GetConfigDump(ctx context.Context, _ *emptypb.Empty) (*pb.ClusterConfigDump, error) {
	if err := user.HasPermissions(ctx, user.ScopeConfigOpt, user.PermRead); err != nil {
		return nil, err
	}
	return c.getConfigDump(ctx)
}

func (c *clusterAPI) DiffConfig(ctx context.Context, req *pb.ClusterConfigDiffRequest) (*pb.ClusterConfigDiffResponse, error) {
	if err := user.HasPermissions(ctx, user.ScopeConfigOpt, user.PermRead); err != nil {
		return nil, err
	}
	current, err := c.getConfigDump(ctx)
	if err != nil {
		return nil, err
	}
	changes, err := diffClusterConfig(current.Options, req.GetDesired(), req.GetPrune())
	if err != nil {
		return nil, err
	}
	return &pb.ClusterConfigDiffResponse{Changes: changes}, nil
}

func (c *clusterAPI) ApplyConfig(ctx context.Context, req *pb.ClusterConfigApplyRequest) (*pb.ClusterConfigApplyResponse, error) {
	if err := user.HasPermissions(ctx, user.ScopeConfigOpt, user.PermRead); err != nil {
		return nil, err
	}
	current, err := c.getConfigDump(ctx)
	if err != nil {
		return nil, err
	}
	changes, err := diffClusterConfig(current.Options, req.GetDesired(), req.GetPrune())
	if err != nil {
		return nil, err
	}
	dryRun := req.DryRun == nil || req.GetDryRun()

	for _, change := range changes {
		perm, ok := requiredConfigPermission(change)
		if !ok {
			continue
		}
		if err := user.HasPermissions(ctx, user.ScopeConfigOpt, perm); err != nil {
			return nil, err
		}
	}

	if dryRun {
		for _, change := range changes {
			c.auditConfigChange(ctx, change, true, "")
		}
		return &pb.ClusterConfigApplyResponse{Changes: changes, DryRun: true}, nil
	}

	for _, change := range changes {
		if change.GetOp() == pb.ClusterConfigChange_NOOP {
			continue
		}
		err := c.applyConfigChange(ctx, change)
		if err != nil {
			change.Error = err.Error()
			c.auditConfigChange(ctx, change, false, change.Error)
			return &pb.ClusterConfigApplyResponse{Changes: changes, DryRun: false}, nil
		}
		change.Applied = true
		c.auditConfigChange(ctx, change, false, "")
	}

	return &pb.ClusterConfigApplyResponse{Changes: changes, DryRun: false}, nil
}

func (c *clusterAPI) getConfigDump(ctx context.Context) (*pb.ClusterConfigDump, error) {
	cmd, err := json.Marshal(map[string]string{"prefix": "config dump", "format": "json-pretty"})
	if err != nil {
		return nil, err
	}
	raw, err := c.radosSvc.ExecMon(ctx, string(cmd))
	if err != nil {
		return nil, err
	}
	options, err := normalizeConfigDump(raw)
	if err != nil {
		return nil, err
	}
	return &pb.ClusterConfigDump{Options: options}, nil
}

func normalizeConfigDump(raw []byte) ([]*pb.ClusterConfigOption, error) {
	var entries []cephConfigDumpEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		var wrapped struct {
			Options []cephConfigDumpEntry `json:"options"`
		}
		if wrappedErr := json.Unmarshal(raw, &wrapped); wrappedErr != nil {
			return nil, fmt.Errorf("decode config dump: %w", err)
		}
		entries = wrapped.Options
	}

	options := make([]*pb.ClusterConfigOption, 0, len(entries))
	for _, entry := range entries {
		section := strings.TrimSpace(entry.Section)
		if section == "" {
			section = strings.TrimSpace(entry.Who)
		}
		option := normalizeConfigOption(&pb.ClusterConfigOption{
			Section:            section,
			Name:               entry.Name,
			Value:              configValueToString(entry.Value),
			Level:              entry.Level,
			CanUpdateAtRuntime: entry.CanUpdateAtRuntime,
			Mask:               entry.Mask,
		})
		if option.Name == "" {
			continue
		}
		options = append(options, option)
	}
	sortConfigOptions(options)
	return options, nil
}

func configValueToString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str
	}
	return strings.TrimSpace(string(raw))
}

func diffClusterConfig(current, desired []*pb.ClusterConfigOption, prune bool) ([]*pb.ClusterConfigChange, error) {
	currentMap, err := configOptionMap(current)
	if err != nil {
		return nil, err
	}
	desiredMap, err := configOptionMap(desired)
	if err != nil {
		return nil, err
	}

	keys := make([]clusterConfigKey, 0, len(desiredMap))
	for key := range desiredMap {
		keys = append(keys, key)
	}
	sortConfigKeys(keys)

	changes := make([]*pb.ClusterConfigChange, 0, len(keys))
	for _, key := range keys {
		desiredOption := desiredMap[key]
		currentOption, exists := currentMap[key]
		change := &pb.ClusterConfigChange{Current: currentOption, Desired: desiredOption}
		if !exists {
			change.Op = pb.ClusterConfigChange_SET
			change.PermissionRequired = "config-opt:create"
		} else if currentOption.GetValue() != desiredOption.GetValue() {
			change.Op = pb.ClusterConfigChange_SET
			change.PermissionRequired = "config-opt:update"
		} else {
			change.Op = pb.ClusterConfigChange_NOOP
		}
		changes = append(changes, change)
	}

	if prune {
		removeKeys := make([]clusterConfigKey, 0)
		for key := range currentMap {
			if _, exists := desiredMap[key]; !exists {
				removeKeys = append(removeKeys, key)
			}
		}
		sortConfigKeys(removeKeys)
		for _, key := range removeKeys {
			changes = append(changes, &pb.ClusterConfigChange{
				Op:                 pb.ClusterConfigChange_RM,
				Current:            currentMap[key],
				PermissionRequired: "config-opt:delete",
			})
		}
	}

	return changes, nil
}

func configOptionMap(options []*pb.ClusterConfigOption) (map[clusterConfigKey]*pb.ClusterConfigOption, error) {
	res := make(map[clusterConfigKey]*pb.ClusterConfigOption, len(options))
	for _, option := range options {
		normalized := normalizeConfigOption(option)
		if normalized.Name == "" {
			return nil, fmt.Errorf("%w: config option name is required", types.ErrInvalidArg)
		}
		key := configKey(normalized)
		if _, exists := res[key]; exists {
			return nil, fmt.Errorf("%w: duplicate config option %s/%s", types.ErrInvalidArg, key.Who, key.Name)
		}
		res[key] = normalized
	}
	return res, nil
}

func normalizeConfigOption(option *pb.ClusterConfigOption) *pb.ClusterConfigOption {
	if option == nil {
		return &pb.ClusterConfigOption{Section: "global"}
	}
	section := strings.TrimSpace(option.GetSection())
	if section == "" {
		section = strings.TrimSpace(option.GetWho())
	}
	if section == "" {
		section = "global"
	}
	return &pb.ClusterConfigOption{
		Section:            section,
		Name:               strings.TrimSpace(option.GetName()),
		Value:              strings.TrimSpace(option.GetValue()),
		Level:              strings.TrimSpace(option.GetLevel()),
		CanUpdateAtRuntime: boolPtr(option.GetCanUpdateAtRuntime()),
		Mask:               stringPtr(strings.TrimSpace(option.GetMask())),
	}
}

func boolPtr(v bool) *bool {
	return &v
}

func stringPtr(v string) *string {
	return &v
}

func sortConfigOptions(options []*pb.ClusterConfigOption) {
	sort.Slice(options, func(i, j int) bool {
		return configKeyLess(configKey(options[i]), configKey(options[j]))
	})
}

func configKey(option *pb.ClusterConfigOption) clusterConfigKey {
	return clusterConfigKey{Who: configSection(option), Name: option.GetName(), Mask: option.GetMask()}
}

func configSection(option *pb.ClusterConfigOption) string {
	section := strings.TrimSpace(option.GetSection())
	if section != "" {
		return section
	}
	section = strings.TrimSpace(option.GetWho())
	if section != "" {
		return section
	}
	return "global"
}

func sortConfigKeys(keys []clusterConfigKey) {
	sort.Slice(keys, func(i, j int) bool { return configKeyLess(keys[i], keys[j]) })
}

func configKeyLess(a, b clusterConfigKey) bool {
	if a.Who != b.Who {
		return a.Who < b.Who
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.Mask < b.Mask
}

func requiredConfigPermission(change *pb.ClusterConfigChange) (user.Permission, bool) {
	switch change.GetPermissionRequired() {
	case "config-opt:create":
		return user.PermCreate, true
	case "config-opt:update":
		return user.PermUpdate, true
	case "config-opt:delete":
		return user.PermDelete, true
	default:
		return 0, false
	}
}

func (c *clusterAPI) applyConfigChange(ctx context.Context, change *pb.ClusterConfigChange) error {
	switch change.GetOp() {
	case pb.ClusterConfigChange_SET:
		option := change.GetDesired()
		cmd := map[string]string{
			"prefix": "config set",
			"who":    configSection(option),
			"name":   option.GetName(),
			"value":  option.GetValue(),
			"format": "json-pretty",
		}
		if option.GetMask() != "" {
			cmd["mask"] = option.GetMask()
		}
		raw, err := json.Marshal(cmd)
		if err != nil {
			return err
		}
		_, err = c.radosSvc.ExecMon(ctx, string(raw))
		return err
	case pb.ClusterConfigChange_RM:
		option := change.GetCurrent()
		cmd := map[string]string{
			"prefix": "config rm",
			"who":    configSection(option),
			"name":   option.GetName(),
			"format": "json-pretty",
		}
		if option.GetMask() != "" {
			cmd["mask"] = option.GetMask()
		}
		raw, err := json.Marshal(cmd)
		if err != nil {
			return err
		}
		_, err = c.radosSvc.ExecMon(ctx, string(raw))
		return err
	default:
		return nil
	}
}

func (c *clusterAPI) auditConfigChange(ctx context.Context, change *pb.ClusterConfigChange, dryRun bool, errMsg string) {
	option := change.GetDesired()
	if option == nil {
		option = change.GetCurrent()
	}
	zerolog.Ctx(ctx).Info().
		Str("audit_event", "cluster_config_apply").
		Str("principal", xctx.GetUsername(ctx)).
		Str("auth_type", xctx.GetAuthType(ctx)).
		Str("api_key_id", xctx.GetAPIKeyID(ctx)).
		Str("operation", change.GetOp().String()).
		Str("permission_required", change.GetPermissionRequired()).
		Str("who", configSection(option)).
		Str("section", option.GetSection()).
		Str("name", option.GetName()).
		Str("mask", option.GetMask()).
		Str("old_value", change.GetCurrent().GetValue()).
		Str("new_value", change.GetDesired().GetValue()).
		Bool("dry_run", dryRun).
		Bool("success", errMsg == "").
		Str("error", errMsg).
		Msg("cluster config change audited")
}
