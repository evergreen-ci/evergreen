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

// Communication is the resolver for the communication field.
func (r *bootstrapSettingsResolver) Communication(ctx context.Context, obj *distro.BootstrapSettings) (string, error) {
	if obj.Communication == "" {
		return distro.CommunicationMethodLegacySSH, nil
	}
	return obj.Communication, nil
}

// Method is the resolver for the method field.
func (r *bootstrapSettingsResolver) Method(ctx context.Context, obj *distro.BootstrapSettings) (string, error) {
	if obj.Method == "" {
		return distro.BootstrapMethodLegacySSH, nil
	}
	return obj.Method, nil
}

// Image is the resolver for the image field.
func (r *containerIsolationSettingsResolver) Image(ctx context.Context, obj *distro.ContainerIsolationSettings) (string, error) {
	// Treat unset images as empty strings because the GraphQL field is non-nullable.
	return obj.Image, nil
}

// Version is the resolver for the version field.
func (r *dispatcherSettingsResolver) Version(ctx context.Context, obj *distro.DispatcherSettings) (string, error) {
	return evergreen.DispatcherVersionRevisedWithDependencies, nil
}

// AvailableRegions is the resolver for the availableRegions field.
func (r *distroResolver) AvailableRegions(ctx context.Context, obj *distro.Distro) ([]string, error) {
	settings := evergreen.GetEnvironment().Settings()
	availableRegions := obj.GetRegionsList(ctx, settings.Providers.AWS.AllowedRegions)
	return availableRegions, nil
}

// BootstrapMethod is the resolver for the bootstrapMethod field.
func (r *distroResolver) BootstrapMethod(ctx context.Context, obj *distro.Distro) (string, error) {
	if obj.BootstrapSettings.Method == "" {
		return distro.BootstrapMethodLegacySSH, nil
	}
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

// Version is the resolver for the version field.
func (r *finderSettingsResolver) Version(ctx context.Context, obj *distro.FinderSettings) (string, error) {
	if obj.Version == "" {
		return evergreen.FinderVersionLegacy, nil
	}
	return obj.Version, nil
}

// AcceptableHostIdleTime is the resolver for the acceptableHostIdleTime field.
func (r *hostAllocatorSettingsResolver) AcceptableHostIdleTime(ctx context.Context, obj *distro.HostAllocatorSettings) (model.APIDuration, error) {
	return model.NewAPIDuration(obj.AcceptableHostIdleTime), nil
}

// Version is the resolver for the version field.
func (r *hostAllocatorSettingsResolver) Version(ctx context.Context, obj *distro.HostAllocatorSettings) (string, error) {
	if obj.Version == "" {
		return evergreen.HostAllocatorUtilization, nil
	}
	return obj.Version, nil
}

// MergeQueueTargetTime is the resolver for the mergeQueueTargetTime field.
func (r *plannerSettingsResolver) MergeQueueTargetTime(ctx context.Context, obj *distro.PlannerSettings) (model.APIDuration, error) {
	return model.NewAPIDuration(obj.MergeQueueTargetTime), nil
}

// TargetTime is the resolver for the targetTime field.
func (r *plannerSettingsResolver) TargetTime(ctx context.Context, obj *distro.PlannerSettings) (model.APIDuration, error) {
	return model.NewAPIDuration(obj.TargetTime), nil
}

// Version is the resolver for the version field.
func (r *plannerSettingsResolver) Version(ctx context.Context, obj *distro.PlannerSettings) (string, error) {
	if obj.Version == "" {
		return evergreen.PlannerVersionTunable, nil
	}
	return obj.Version, nil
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

// BootstrapSettings returns BootstrapSettingsResolver implementation.
func (r *Resolver) BootstrapSettings() BootstrapSettingsResolver {
	return &bootstrapSettingsResolver{r}
}

// ContainerIsolationSettings returns ContainerIsolationSettingsResolver implementation.
func (r *Resolver) ContainerIsolationSettings() ContainerIsolationSettingsResolver {
	return &containerIsolationSettingsResolver{r}
}

// DispatcherSettings returns DispatcherSettingsResolver implementation.
func (r *Resolver) DispatcherSettings() DispatcherSettingsResolver {
	return &dispatcherSettingsResolver{r}
}

// Distro returns DistroResolver implementation.
func (r *Resolver) Distro() DistroResolver { return &distroResolver{r} }

// FinderSettings returns FinderSettingsResolver implementation.
func (r *Resolver) FinderSettings() FinderSettingsResolver { return &finderSettingsResolver{r} }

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

type bootstrapSettingsResolver struct{ *Resolver }
type containerIsolationSettingsResolver struct{ *Resolver }
type dispatcherSettingsResolver struct{ *Resolver }
type distroResolver struct{ *Resolver }
type finderSettingsResolver struct{ *Resolver }
type hostAllocatorSettingsResolver struct{ *Resolver }
type plannerSettingsResolver struct{ *Resolver }
type distroInputResolver struct{ *Resolver }
type hostAllocatorSettingsInputResolver struct{ *Resolver }
type plannerSettingsInputResolver struct{ *Resolver }
