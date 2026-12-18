package operations

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"github.com/urfave/cli"
)

func PatchSetModule() cli.Command {
	const largeFlagName = "large"

	return cli.Command{
		Name:    "patch-set-module",
		Aliases: []string{"set-module"},
		Usage:   "update or add module to an existing patch",
		Flags: mergeFlagSlices(addModuleFlag(), addSkipConfirmFlag(), addRefFlag(), addUncommittedChangesFlag(),
			addPatchFinalizeFlag(
				cli.BoolFlag{
					Name:  largeFlagName,
					Usage: "enable submitting larger patches (>16MB)",
				},
				cli.StringFlag{
					Name:  joinFlagNames(patchIDFlagName, "id", "i"),
					Usage: "specify the ID of a patch (defaults to user's latest submitted patch)",
				})),
		Before: mergeBeforeFuncs(
			autoUpdateCLI,
			setPlainLogger,
			requireModuleFlag,
			mutuallyExclusiveArgs(false, uncommittedChangesFlag, preserveCommitsFlag),
		),
		Action: func(c *cli.Context) error {
			params := &patchParams{
				Project:         c.String(moduleFlagName),
				SkipConfirm:     c.Bool(skipConfirmFlagName),
				Finalize:        c.Bool(patchFinalizeFlagName),
				Large:           c.Bool(largeFlagName),
				Ref:             c.String(refFlagName),
				Uncommitted:     c.Bool(uncommittedChangesFlag),
				PreserveCommits: c.Bool(preserveCommitsFlag),
			}
			confPath := c.Parent().String(ConfFlagName)
			moduleName := c.String(moduleFlagName)
			patchID := c.String(patchIDFlagName)
			args := c.Args()

			conf, err := NewClientSettings(confPath)
			if err != nil {
				return errors.Wrap(err, "loading configuration")
			}
			ac, rc, err := conf.getLegacyClients()
			if err != nil {
				return errors.Wrap(err, "setting up legacy Evergreen client")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			comm, err := conf.setupRestCommunicator(ctx, false)
			if err != nil {
				return errors.Wrap(err, "setting up REST communicator")
			}
			defer comm.Close()

			var existingPatch *patch.Patch
			if patchID == "" {
				patchList, err := ac.GetPatches(1)
				if err != nil {
					return errors.Wrapf(err, "getting latest patch from user")
				}
				if len(patchList) == 0 {
					return errors.New("no patches found from user")
				}
				existingPatch = &patchList[0]
				patchID = existingPatch.Id.Hex()
			} else {
				existingPatch, err = ac.GetPatch(patchID)
			}
			if err != nil {
				return errors.Wrapf(err, "getting patch '%s'", patchID)
			}

			module, err := conf.getModule(patchID, moduleName)
			if err != nil {
				return err
			}
			if err := addModuleToPatch(ctx, params, args, conf, existingPatch, module, ""); err != nil {
				return err
			}
			if params.Finalize {
				shouldContinue, err := checkForLargeNumFinalizedTasks(ctx, comm, rc, params, patchID)
				if err != nil {
					return err
				}
				if shouldContinue {
					if err = ac.FinalizePatch(ctx, patchID); err != nil {
						return errors.Wrapf(err, "finalizing patch '%s'", patchID)
					}
				}
				grip.Info(ctx, "Patch finalized.")
			}
			return nil
		},
	}
}

func addModuleToPatch(ctx context.Context, params *patchParams, args cli.Args, conf *ClientSettings,
	p *patch.Patch, module *model.Module, modulePath string) error {
	patchId := p.Id.Hex()

	preserveCommits := params.PreserveCommits || conf.PreserveCommits
	if !params.SkipConfirm {
		keepGoing, err := confirmUncommittedChanges(modulePath, preserveCommits, params.Uncommitted || conf.UncommittedChanges)
		if err != nil {
			return errors.Wrap(err, "confirming uncommitted changes")
		}
		if !keepGoing {
			return errors.New("patch aborted")
		}
	}

	ref := params.Ref
	if params.Uncommitted || conf.UncommittedChanges || params.IncludeModules {
		ref = ""
	}

	// Diff against the module branch.
	diffData, err := loadGitData(modulePath, "", module.Branch, ref, "", preserveCommits, args...)
	if err != nil {
		return err
	}
	if err = validatePatchSize(diffData, params.Large); err != nil {
		return err
	}

	if !params.IncludeModules {
		if configFiles := getChangedEvergreenConfigFiles(ctx, modulePath, diffData.base, ref, args...); len(configFiles) > 0 {
			grip.Warningf(ctx, "Module '%s' changes Evergreen config files:\n\t%s\n"+
				"set-module doesn't update the patch's project config, so if the project includes these files, "+
				"the changes won't apply. To test them, create the patch with 'evergreen patch --include-modules' instead.",
				module.Name, strings.Join(configFiles, "\n\t"))
		}
	}

	if !params.SkipConfirm {
		grip.Infof(ctx, "Using branch '%s' for module '%s'.", module.Branch, module.Name)
		if diffData.patchSummary != "" {
			grip.Info(ctx, diffData.patchSummary)
		}
		if len(diffData.fullPatch) > 0 {
			if !confirm("This is a summary of the module patch to be submitted. Include this module's changes?", true) {
				return nil
			}
		} else {
			if !confirm("Patch submission for the module is empty. Continue?", true) {
				return nil
			}
		}
	}
	moduleParams := UpdatePatchModuleParams{
		patchID: patchId,
		module:  module.Name,
		patch:   diffData.fullPatch,
		base:    diffData.base,
	}
	ac, _, err := conf.getLegacyClients()
	if err != nil {
		return errors.Wrap(err, "setting up legacy Evergreen client")
	}
	err = ac.UpdatePatchModule(ctx, moduleParams)
	if err != nil {
		return err
	}
	grip.Infof(ctx, "Module '%s' updated, base commit is '%s' (and will override the manifest).", module.Name, diffData.base)
	return nil
}

// evergreenConfigKeysRegexp matches top-level keys that only show up in
// Evergreen project config.
var evergreenConfigKeysRegexp = regexp.MustCompile(`(?m)^(tasks|buildvariants|task_groups|functions|pre|post|timeout|modules):`)

// getChangedEvergreenConfigFiles returns the YAML files changed between base
// and ref (or the working tree if ref is empty) that look like Evergreen
// project config. It's best effort, so it returns nothing if git fails.
// Included files can use anchors from other files, so this checks for
// top-level keys instead of parsing them.
func getChangedEvergreenConfigFiles(ctx context.Context, modulePath, base, ref string, extraArgs ...string) []string {
	diffArgs := append([]string{"--name-only", "-z", "--diff-filter=d"}, extraArgs...)
	out, err := gitDiff(modulePath, base, ref, "", diffArgs...)
	if err != nil {
		grip.Debug(ctx, message.WrapError(err, message.Fields{
			"message":     "getting changed files in module",
			"module_path": modulePath,
			"base":        base,
			"ref":         ref,
		}))
		return nil
	}
	var root string
	if ref == "" {
		root, err = gitCmdWithDir("rev-parse", modulePath, "--show-toplevel")
		if err != nil {
			grip.Debug(ctx, message.WrapError(err, message.Fields{
				"message":     "getting module repo root",
				"module_path": modulePath,
			}))
			return nil
		}
		root = strings.TrimSpace(root)
	}

	var configFiles []string
	for file := range strings.SplitSeq(out, "\x00") {
		if ext := filepath.Ext(file); ext != ".yml" && ext != ".yaml" {
			continue
		}
		var contents []byte
		if ref == "" {
			contents, err = os.ReadFile(filepath.Join(root, file))
		} else {
			var blob string
			blob, err = gitCmdWithDir("show", modulePath, ref+":"+file)
			contents = []byte(blob)
		}
		if err != nil {
			grip.Debug(ctx, message.WrapError(err, message.Fields{
				"message":     "reading changed module file",
				"module_path": modulePath,
				"file":        file,
				"ref":         ref,
			}))
			continue
		}
		if evergreenConfigKeysRegexp.Match(contents) {
			configFiles = append(configFiles, file)
		}
	}
	return configFiles
}

func PatchRemoveModule() cli.Command {
	return cli.Command{
		Name:    "patch-remove-module",
		Aliases: []string{"rm-module", "patch-rm-module"},
		Usage:   "remove a module from an existing patch",
		Flags:   mergeFlagSlices(addPatchIDFlag(), addModuleFlag()),
		Before:  mergeBeforeFuncs(requirePatchIDFlag, requireModuleFlag),
		Action: func(c *cli.Context) error {
			confPath := c.Parent().String(ConfFlagName)
			patchID := c.String(patchIDFlagName)
			module := c.String(moduleFlagName)

			conf, err := NewClientSettings(confPath)
			if err != nil {
				return errors.Wrap(err, "loading configuration")
			}

			ac, _, err := conf.getLegacyClients()
			if err != nil {
				return errors.Wrap(err, "setting up legacy Evergreen client")
			}

			err = ac.DeletePatchModule(patchID, module)
			if err != nil {
				return err
			}

			fmt.Println("Module removed.")
			return nil
		},
	}
}
