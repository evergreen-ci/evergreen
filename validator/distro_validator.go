package validator

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/cloud"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/bson"
)

const (
	unauthorizedDistroCharacters = "|"
)

// invalidUserChars matches a distro login user that is unsafe to place on a
// command line.
var invalidUserChars = regexp.MustCompile(`^-|[[:space:]\x60$;&'"\\<>()|*?\[\]{}~#]`)

type distroValidator func(context.Context, *distro.Distro, *evergreen.Settings) ValidationErrors

// Functions used to validate the syntax of a distro object.
var distroSyntaxValidators = []distroValidator{
	ensureHasNonZeroID,
	ensureHasRequiredFields,
	ensureValidLoginUser,
	ensureValidSSHOptions,
	ensureValidExpansions,
	ensureStaticHostsAreNotSpawnable,
	ensureValidContainerPool,
	ensureValidArch,
	ensureValidBootstrapSettings,
	ensureValidStaticBootstrapSettings,
	ensureHasNoUnauthorizedCharacters,
	ensureHasValidHostAllocatorSettings,
	ensureHasValidPlannerSettings,
	ensureHasValidFinderSettings,
	ensureHasValidDispatcherSettings,
	ensureHasValidVirtualWorkstationSettings,
}

// CheckDistro checks if the distro configuration syntax is valid. Returns
// a slice of any validation errors found.
func CheckDistro(ctx context.Context, d *distro.Distro, s *evergreen.Settings, newDistro bool) (ValidationErrors, error) {
	validationErrs := ValidationErrors{}
	var allDistroIDs, allDistroAliases []string
	var err error
	if newDistro || len(d.Aliases) > 0 {
		allDistroIDs, allDistroAliases, _, err = getDistros(ctx)
		if err != nil {
			return nil, err
		}
	}

	if newDistro {
		validationErrs = append(validationErrs, ensureUniqueId(d, allDistroIDs, allDistroAliases)...)
	}

	validationErrs = append(validationErrs, validateAliases(d, allDistroAliases, allDistroIDs)...)

	for _, v := range distroSyntaxValidators {
		validationErrs = append(validationErrs, v(ctx, d, s)...)
	}

	imageValidationErrs, err := validateImageID(ctx, d)
	if err != nil {
		return nil, err
	}
	validationErrs = append(validationErrs, imageValidationErrs...)

	return validationErrs, nil
}

// ensureStaticHostsAreNotSpawnable makes sure that any static distro cannot also be spawnable.
func ensureStaticHostsAreNotSpawnable(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if d.SpawnAllowed && d.Provider == evergreen.ProviderNameStatic {
		return ValidationErrors{
			{
				Message: fmt.Sprintf("static distro %s cannot be spawnable", d.Id),
				Level:   Error,
			},
		}
	}

	return nil
}

// ensureHasRequiredFields check that the distro configuration has all the required fields
func ensureHasRequiredFields(ctx context.Context, d *distro.Distro, _ *evergreen.Settings) ValidationErrors {
	errs := ValidationErrors{}

	if d.Id == "" {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("distro '%v' cannot be blank", distro.IdKey),
			Level:   Error,
		})
	}

	if d.Arch == "" {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("distro '%v' cannot be blank", distro.ArchKey),
			Level:   Error,
		})
	}

	if d.User == "" {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("distro '%v' cannot be blank", distro.UserKey),
			Level:   Error,
		})
	}

	if d.WorkDir == "" {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("distro '%v' cannot be blank", distro.WorkDirKey),
			Level:   Error,
		})
	}

	if d.Provider == "" {
		return append(errs, ValidationError{
			Message: fmt.Sprintf("distro '%v' cannot be blank", distro.ProviderKey),
			Level:   Error,
		})
	}
	if evergreen.IsEc2Provider(d.Provider) && len(d.ProviderSettingsList) > 1 {
		return append(errs, validateMultipleProviderSettings(d)...)
	} else if err := validateSingleProviderSettings(d); err != nil {
		errs = append(errs, ValidationError{
			Message: err.Error(),
			Level:   Error,
		})
	}
	return errs
}

func validateMultipleProviderSettings(d *distro.Distro) ValidationErrors {
	errs := ValidationErrors{}
	definedRegions := map[string]bool{}
	for _, doc := range d.ProviderSettingsList {
		region, ok := doc.Lookup("region").StringValueOK()
		if !ok {
			region = evergreen.DefaultEC2Region
		}
		if definedRegions[region] {
			errs = append(errs, ValidationError{
				Message: fmt.Sprintf("defined region %s more than once", region),
				Level:   Error,
			})
			continue
		}
		definedRegions[region] = true
		bytes, err := doc.MarshalBSON()
		if err != nil {
			errs = append(errs, ValidationError{
				Message: errors.Wrap(err, "marshalling provider setting into bson").Error(),
				Level:   Error,
			})
			continue
		}

		settings := &cloud.EC2ProviderSettings{}
		if err := bson.Unmarshal(bytes, settings); err != nil {
			errs = append(errs, ValidationError{
				Message: errors.Wrap(err, "unmarshalling bson into provider settings").Error(),
				Level:   Error,
			})
			continue
		}
		if err := settings.Validate(); err != nil {

			errs = append(errs, ValidationError{
				Message: errors.Wrapf(err, "validating settings for region '%s'", region).Error(),
				Level:   Error,
			})
		}
	}
	return errs
}

func validateSingleProviderSettings(d *distro.Distro) error {
	settings, err := cloud.GetSettings(d.Provider)
	if err != nil {
		return errors.WithStack(err)
	}
	if err = settings.FromDistroSettings(*d, ""); err != nil {
		return errors.Wrapf(err, "distro '%v' decode error", distro.ProviderSettingsListKey)
	}

	if err := settings.Validate(); err != nil {
		return errors.Wrap(err, "validating settings")
	}
	return nil
}

// ensureUniqueId checks that the distro's id does not collide with an existing id or an alias.
func ensureUniqueId(d *distro.Distro, distroIds []string, distroAliases []string) ValidationErrors {
	if slices.Contains(distroIds, d.Id) {
		return ValidationErrors{{Error, fmt.Sprintf("distro '%v' uses an existing identifier", d.Id)}}
	}
	if slices.Contains(distroAliases, d.Id) {
		return ValidationErrors{{Error, fmt.Sprintf("distro '%v' uses an existing alias name", d.Id)}}
	}
	return nil
}

func ensureValidAliases(d *distro.Distro, allDistroIDs []string) ValidationErrors {
	var errs ValidationErrors
	for _, a := range d.Aliases {
		if d.Id == a {
			errs = append(errs, ValidationError{
				Level:   Error,
				Message: fmt.Sprintf("'%s' cannot be an distro alias of itself", a),
			})
		}
		if slices.Contains(allDistroIDs, a) {
			errs = append(errs, ValidationError{
				Level:   Error,
				Message: fmt.Sprintf("alias '%s' cannot match an existing distro ID", a),
			})
		}
	}
	return errs
}

func ensureNoAliases(d *distro.Distro, distroAliases []string) ValidationErrors {
	var errs ValidationErrors
	if len(d.Aliases) != 0 {
		errs = append(errs, ValidationError{
			Level:   Error,
			Message: fmt.Sprintf("'%s' cannot have aliases", d.Id),
		})
	}
	if slices.Contains(distroAliases, d.Id) {
		errs = append(errs, ValidationError{
			Level:   Error,
			Message: fmt.Sprintf("cannot have alias that resolves to '%s'", d.Id),
		})
	}
	return errs
}

// ensureValidExpansions checks that no expansion option key is blank.
func ensureValidExpansions(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	for _, e := range d.Expansions {
		if e.Key == "" {
			return ValidationErrors{{Error, "distro cannot be blank expansion key"}}
		}
	}
	return nil
}

// ensureValidSSHOptions checks that no SSH option key is blank.
func ensureValidSSHOptions(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if slices.Contains(d.SSHOptions, "") {
		return ValidationErrors{{Error, "distro cannot be blank SSH option"}}
	}
	return nil
}

// ensureValidArch checks that the architecture is one of the supported
// architectures.
func ensureValidArch(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if err := distro.ValidateArch(d.Arch); err != nil {
		return ValidationErrors{{Level: Error, Message: errors.Wrap(err, "validating arch").Error()}}
	}
	return nil
}

// ensureValidBootstrapSettings checks that the bootstrap method
// is one of the supported methods, the communication method is one of the
// supported methods, and the two together form a valid combination.
func ensureValidBootstrapSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if err := d.ValidateBootstrapSettings(); err != nil {
		return ValidationErrors{{Level: Error, Message: err.Error()}}
	}
	return nil
}

// ensureValidBootstrapSettingsForStaticDistro checks that static hosts are
// bootstrapped with one of the allowed methods.
func ensureValidStaticBootstrapSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if d.Provider == evergreen.ProviderNameStatic && d.BootstrapSettings.Method == distro.BootstrapMethodUserData {
		return ValidationErrors{
			{
				Message: fmt.Sprintf("static distro %s cannot be bootstrapped with user data", d.Id),
				Level:   Error,
			},
		}
	}
	return nil
}

func ensureHasNonZeroID(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if d == nil {
		return ValidationErrors{{Error, "distro cannot be nil"}}
	}

	if d.Id == "" {
		return ValidationErrors{{Error, "distro must specify id"}}
	}

	return nil
}

// ensureHasNoUnauthorizedCharacters checks that the distro name does not contain any unauthorized character.
func ensureHasNoUnauthorizedCharacters(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if strings.ContainsAny(d.Id, unauthorizedDistroCharacters) {
		message := fmt.Sprintf("distro '%v' contains unauthorized characters (%v)", d.Id, unauthorizedDistroCharacters)
		return ValidationErrors{{Error, message}}
	}
	return nil
}

// ensureValidLoginUser checks that the distro's login user cannot be parsed as
// a command-line option or metacharacter wherever it is placed on a command
// line. A blank user is reported by ensureHasRequiredFields.
func ensureValidLoginUser(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if d.User != "" && invalidUserChars.MatchString(d.User) {
		message := fmt.Sprintf("distro '%v' login user '%s' is invalid: it cannot start with '-' or contain whitespace or shell metacharacters", d.Id, d.User)
		return ValidationErrors{{Error, message}}
	}
	return nil
}

// ensureValidContainerPool checks that a distro's container pool exists and
// has a valid distro capable of hosting containers
func ensureValidContainerPool(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if d.ContainerPool != "" {
		// check if container pool exists
		pool := s.ContainerPools.GetContainerPool(d.ContainerPool)
		if pool == nil {
			return ValidationErrors{{Error, "distro container pool does not exist"}}
		}
		// warn if container pool exists without valid distro
		err := distro.ValidateContainerPoolDistros(ctx, s)
		if err != nil {
			return ValidationErrors{{Error, "error in container pool settings: " + err.Error()}}
		}
	}
	return nil
}

// ensureHasValidHostAllocatorSettings checks that the distro's HostAllocatorSettings are valid
func ensureHasValidHostAllocatorSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	errs := ValidationErrors{}
	settings := d.HostAllocatorSettings

	if !slices.Contains(evergreen.ValidHostAllocators, settings.Version) {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.version '%s' for distro '%s'", settings.Version, d.Id),
			Level:   Error,
		})
	}
	if settings.MinimumHosts < 0 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.minimum_hosts value of %d for distro '%s' - its value must be a non-negative integer", settings.MinimumHosts, d.Id),
			Level:   Error,
		})
	}
	if settings.MaximumHosts < 0 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.maximum_hosts value of %d for distro '%s' - its value must be a non-negative integer", settings.MaximumHosts, d.Id),
			Level:   Error,
		})
	}
	if !slices.Contains(evergreen.ValidHostAllocatorRoundingRules, settings.RoundingRule) {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.rounding_rule value of %s for distro '%s' - its value must be %s", settings.RoundingRule, d.Id, evergreen.ValidHostAllocatorRoundingRules),
			Level:   Error,
		})
	}
	if !slices.Contains(evergreen.ValidHostAllocatorFeedbackRules, settings.FeedbackRule) {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.feedback_rule value of %s for distro '%s' - its value must be %s", settings.FeedbackRule, d.Id, evergreen.ValidHostAllocatorFeedbackRules),
			Level:   Error,
		})
	}
	if !slices.Contains(evergreen.ValidHostsOverallocatedRules, settings.HostsOverallocatedRule) {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.hosts_overallocated_rule value of %s for distro '%s' - its value must be %s", settings.FeedbackRule, d.Id, evergreen.ValidHostsOverallocatedRules),
			Level:   Error,
		})
	}
	if settings.AcceptableHostIdleTime < 0 {
		ms := settings.AcceptableHostIdleTime / time.Millisecond
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.acceptable_host_idle_time value of %dms for distro '%s' - its value must be a non-negative integer", ms, d.Id),
			Level:   Error,
		})
	} else if settings.AcceptableHostIdleTime != 0 && (settings.AcceptableHostIdleTime < time.Second) {
		ms := settings.AcceptableHostIdleTime / time.Millisecond
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.acceptable_host_idle_time value of %dms for distro '%s' - its millisecond value must convert directly to units of seconds", ms, d.Id),
			Level:   Error,
		})
	} else if settings.AcceptableHostIdleTime%time.Second != 0 {
		ms := settings.AcceptableHostIdleTime / time.Millisecond
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.acceptable_host_idle_time value of %dms for distro '%s' - its millisecond value must convert directly to units of seconds", ms, d.Id),
			Level:   Error,
		})
	}
	if settings.FutureHostFraction < 0 || settings.FutureHostFraction > 1 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid host_allocator_settings.future_host_fraction value of %f for distro '%s' - its value must be a fraction between 0 and 1, inclusive", settings.FutureHostFraction, d.Id),
			Level:   Error,
		})
	}

	return errs
}

// validateWholeSecondDuration checks that a distro duration setting is non-negative and expressible
// in whole seconds.
func validateWholeSecondDuration(name string, value time.Duration, distroID string) ValidationErrors {
	if value < 0 {
		return ValidationErrors{{
			Message: fmt.Sprintf("invalid %s value of %dms for distro '%s' - its value must be a non-negative integer", name, value/time.Millisecond, distroID),
			Level:   Error,
		}}
	}
	if value%time.Second != 0 {
		return ValidationErrors{{
			Message: fmt.Sprintf("invalid %s value of %dms for distro '%s' - its value must convert directly to units of seconds", name, value/time.Millisecond, distroID),
			Level:   Error,
		}}
	}

	return nil
}

// ensureHasValidPlannerSettings checks that the distro's PlannerSettings are valid
func ensureHasValidPlannerSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	errs := ValidationErrors{}
	settings := d.PlannerSettings

	if !slices.Contains(evergreen.ValidTaskPlannerVersions, settings.Version) {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.version '%s' for distro '%s'", settings.Version, d.Id),
			Level:   Error,
		})
	}
	errs = append(errs, validateWholeSecondDuration("planner_settings.target_time", settings.TargetTime, d.Id)...)
	errs = append(errs, validateWholeSecondDuration("planner_settings.merge_queue_target_time", settings.MergeQueueTargetTime, d.Id)...)
	if settings.PatchFactor < 0 || settings.PatchFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.patch_factor value of %d for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.PatchFactor, d.Id),
			Level:   Error,
		})
	}
	if settings.PatchTimeInQueueFactor < 0 || settings.PatchTimeInQueueFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.patch_time_in_queue_factor value of %d for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.PatchTimeInQueueFactor, d.Id),
			Level:   Error,
		})
	}
	if settings.CommitQueueFactor < 0 || settings.CommitQueueFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.commit_queue_factor value of %d for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.CommitQueueFactor, d.Id),
			Level:   Error,
		})
	}
	if settings.MainlineTimeInQueueFactor < 0 || settings.MainlineTimeInQueueFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.mainline_time_in_queue_factor value of %d for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.MainlineTimeInQueueFactor, d.Id),
			Level:   Error,
		})
	}
	if settings.ExpectedRuntimeFactor < 0 || settings.ExpectedRuntimeFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.expected_runtime_factor value of %d for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.ExpectedRuntimeFactor, d.Id),
			Level:   Error,
		})
	}
	if settings.GenerateTaskFactor < 0 || settings.GenerateTaskFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.generate_task_factor value of %d for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.GenerateTaskFactor, d.Id),
			Level:   Error,
		})
	}
	if settings.NumDependentsFactor < 0 || settings.NumDependentsFactor > 100 {
		errs = append(errs, ValidationError{
			Message: fmt.Sprintf("invalid planner_settings.num_dependents_factor value of %f for distro '%s' - its value must be a non-negative integer between 0 and 100, inclusive", settings.NumDependentsFactor, d.Id),
			Level:   Error,
		})
	}

	return errs
}

// ensureHasValidFinderSettings checks that the distro's FinderSettings are valid
func ensureHasValidFinderSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if !slices.Contains(evergreen.ValidTaskFinderVersions, d.FinderSettings.Version) {
		return ValidationErrors{
			{
				Message: fmt.Sprintf("invalid finder_settings.version '%s' for distro '%s'", d.FinderSettings.Version, d.Id),
				Level:   Error,
			},
		}
	}

	return nil
}

// ensureHasValidDispatcherSettings checks that the distro's DispatcherSettings are valid
func ensureHasValidDispatcherSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if !slices.Contains(evergreen.ValidTaskDispatcherVersions, d.DispatcherSettings.Version) {
		return ValidationErrors{
			{
				Message: fmt.Sprintf("invalid dispatcher_settings.version '%s' for distro '%s'", d.DispatcherSettings.Version, d.Id),
				Level:   Error,
			},
		}
	}

	return nil
}

func ensureHasValidVirtualWorkstationSettings(ctx context.Context, d *distro.Distro, s *evergreen.Settings) ValidationErrors {
	if !d.IsVirtualWorkstation {
		return nil
	}
	var errs ValidationErrors
	if d.HomeVolumeSettings.FormatCommand == "" {
		errs = append(errs, ValidationError{
			Message: "missing format command",
			Level:   Error,
		})
	}
	linuxArchs := []string{
		evergreen.ArchLinuxPpc64le,
		evergreen.ArchLinuxS390x,
		evergreen.ArchLinuxArm64,
		evergreen.ArchLinuxAmd64,
	}

	if !slices.Contains(linuxArchs, d.Arch) {
		errs = append(errs, ValidationError{
			Message: "workstation distros must use Linux with a supported CPU architecture",
			Level:   Error,
		})
	}
	return errs
}

func validateAliases(d *distro.Distro, allDistroAliases, allDistroIDs []string) ValidationErrors {
	var validationErrs ValidationErrors
	// Parent and container distros do not support aliases.
	if d.ContainerPool != "" || d.Provider == evergreen.ProviderNameDocker {
		validationErrs = append(validationErrs, ensureNoAliases(d, allDistroAliases)...)
	}
	if len(d.Aliases) > 0 {
		validationErrs = append(validationErrs, ensureValidAliases(d, allDistroIDs)...)
	}
	return validationErrs
}

func validateImageID(ctx context.Context, d *distro.Distro) (ValidationErrors, error) {
	var validationErrs ValidationErrors

	// Only validate if image ID exists, as it may be blank.
	if d.ImageID != "" {
		config, err := evergreen.GetConfig(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "getting Evergreen configuration")
		}
		c := thirdparty.NewRuntimeEnvironmentsClient(config.RuntimeEnvironments.BaseURL, config.RuntimeEnvironments.APIKey)
		imageNames, err := c.GetImageNames(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "getting list of image names from runtime environments API")
		}
		if !slices.Contains(imageNames, d.ImageID) {
			validationErrs = append(validationErrs, ValidationError{Level: Error, Message: fmt.Sprintf("'%s' is not an available image", d.ImageID)})
		}
	}
	return validationErrs, nil
}
