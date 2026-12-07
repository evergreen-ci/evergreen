package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evergreen-ci/birch"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/utility"
)

// Image is the resolver for the image field.
func (r *containerIsolationSettingsResolver) Image(ctx context.Context, obj *distro.ContainerIsolationSettings) (string, error) {
	// Treat unset images as empty strings because the GraphQL field is non-nullable.
	return obj.Image, nil
}

// AvailableRegions is the resolver for the availableRegions field.
func (r *distroResolver) AvailableRegions(ctx context.Context, obj *distro.Distro) ([]string, error) {
	settings := evergreen.GetEnvironment().Settings()
	availableRegions := obj.GetRegionsList(ctx, settings.Providers.AWS.AllowedRegions)
	return availableRegions, nil
}

// BootstrapMethod is the resolver for the bootstrapMethod field.
func (r *distroResolver) BootstrapMethod(ctx context.Context, obj *distro.Distro) (string, error) {
	return obj.BootstrapSettings.Method, nil
}

// ProviderSettingsList is the resolver for the providerSettingsList field.
func (r *distroResolver) ProviderSettingsList(ctx context.Context, obj *distro.Distro) ([]map[string]any, error) {
	settings := []map[string]any{}
	for _, entry := range obj.ProviderSettingsList {
		settings = append(settings, entry.ExportMap())
	}

	return settings, nil
}

// AcceptableHostIdleTime is the resolver for the acceptableHostIdleTime field.
func (r *hostAllocatorSettingsResolver) AcceptableHostIdleTime(ctx context.Context, obj *distro.HostAllocatorSettings) (model.APIDuration, error) {
	return model.NewAPIDuration(obj.AcceptableHostIdleTime), nil
}

// MergeQueueTargetTime is the resolver for the mergeQueueTargetTime field.
func (r *plannerSettingsResolver) MergeQueueTargetTime(ctx context.Context, obj *distro.PlannerSettings) (model.APIDuration, error) {
	return model.NewAPIDuration(obj.MergeQueueTargetTime), nil
}

// TargetTime is the resolver for the targetTime field.
func (r *plannerSettingsResolver) TargetTime(ctx context.Context, obj *distro.PlannerSettings) (model.APIDuration, error) {
	return model.NewAPIDuration(obj.TargetTime), nil
}

// ProviderSettingsList is the resolver for the providerSettingsList field.
func (r *distroInputResolver) ProviderSettingsList(ctx context.Context, obj *distro.Distro, data []map[string]any) error {
	settings := []*birch.Document{}
	for _, entry := range data {
		newEntry, err := json.Marshal(entry)
		if err != nil {
			return InternalServerError.Send(ctx, fmt.Sprintf("marshalling provider settings entry: %s", err.Error()))
		}
		doc := &birch.Document{}
		if err = json.Unmarshal(newEntry, doc); err != nil {
			return InternalServerError.Send(ctx, fmt.Sprintf("converting map to birch: %s", err.Error()))
		}
		settings = append(settings, doc)
	}
	obj.ProviderSettingsList = settings
	return nil
}

// AcceptableHostIdleTime is the resolver for the acceptableHostIdleTime field.
func (r *hostAllocatorSettingsInputResolver) AcceptableHostIdleTime(ctx context.Context, obj *distro.HostAllocatorSettings, data int) error {
	obj.AcceptableHostIdleTime = time.Duration(data) * time.Millisecond
	return nil
}

// MergeQueueTargetTime is the resolver for the mergeQueueTargetTime field.
func (r *plannerSettingsInputResolver) MergeQueueTargetTime(ctx context.Context, obj *distro.PlannerSettings, data *int) error {
	obj.MergeQueueTargetTime = time.Duration(utility.FromIntPtr(data)) * time.Millisecond
	return nil
}

// TargetTime is the resolver for the targetTime field.
func (r *plannerSettingsInputResolver) TargetTime(ctx context.Context, obj *distro.PlannerSettings, data int) error {
	obj.TargetTime = time.Duration(data) * time.Millisecond
	return nil
}

// ContainerIsolationSettings returns ContainerIsolationSettingsResolver implementation.
func (r *Resolver) ContainerIsolationSettings() ContainerIsolationSettingsResolver {
	return &containerIsolationSettingsResolver{r}
}

// Distro returns DistroResolver implementation.
func (r *Resolver) Distro() DistroResolver { return &distroResolver{r} }

// HostAllocatorSettings returns HostAllocatorSettingsResolver implementation.
func (r *Resolver) HostAllocatorSettings() HostAllocatorSettingsResolver {
	return &hostAllocatorSettingsResolver{r}
}

// PlannerSettings returns PlannerSettingsResolver implementation.
func (r *Resolver) PlannerSettings() PlannerSettingsResolver { return &plannerSettingsResolver{r} }

// DistroInput returns DistroInputResolver implementation.
func (r *Resolver) DistroInput() DistroInputResolver { return &distroInputResolver{r} }

// HostAllocatorSettingsInput returns HostAllocatorSettingsInputResolver implementation.
func (r *Resolver) HostAllocatorSettingsInput() HostAllocatorSettingsInputResolver {
	return &hostAllocatorSettingsInputResolver{r}
}

// PlannerSettingsInput returns PlannerSettingsInputResolver implementation.
func (r *Resolver) PlannerSettingsInput() PlannerSettingsInputResolver {
	return &plannerSettingsInputResolver{r}
}

type containerIsolationSettingsResolver struct{ *Resolver }
type distroResolver struct{ *Resolver }
type hostAllocatorSettingsResolver struct{ *Resolver }
type plannerSettingsResolver struct{ *Resolver }
type distroInputResolver struct{ *Resolver }
type hostAllocatorSettingsInputResolver struct{ *Resolver }
type plannerSettingsInputResolver struct{ *Resolver }
