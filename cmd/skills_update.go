/*
 * TencentBlueKing is pleased to support the open source community by making
 * 蓝鲸智云 - bk-cli (BlueKing - Cli) available.
 * Copyright (C) Tencent. All rights reserved.
 * Licensed under the MIT License (the "License"); you may not use this file except
 * in compliance with the License. You may obtain a copy of the License at
 *
 *     http://opensource.org/licenses/MIT
 *
 * Unless required by applicable law or agreed to in writing, software distributed under
 * the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND,
 * either express or implied. See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * We undertake not to change the open source license (MIT license) applicable
 * to the current version of the project delivered to anyone in the future.
 */

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/TencentBlueKing/bk-cli/internal/output"
	"github.com/TencentBlueKing/bk-cli/internal/skillpkg"
	"github.com/TencentBlueKing/bk-cli/internal/skillsource"
	syslib "github.com/TencentBlueKing/bk-cli/internal/system"
	systemcmd "github.com/TencentBlueKing/bk-cli/internal/systemcmd"
)

type skillUpdateOptions struct {
	agent, dir, stage string
	global, force     bool
	headers           []string
}

func newSkillsUpdateCmd(deps systemcmd.BuildDeps) *cobra.Command {
	var opts skillUpdateOptions
	cmd := &cobra.Command{
		Use:   "update [name]",
		Short: "Safely update tracked Skill installations from their recorded source",
		Args:  cobra.MaximumNArgs(1),
		Long: `Update one tracked Skill by name, or all tracked Skills in the target agent
directory when [name] is omitted.
Each Skill must have a valid .bk-cli-install.json tracking record. Without
--force, updates succeed automatically only when the source matches and local
files are unmodified compared to the recorded content hash. Locally modified
directories are preserved and require --force to overwrite.`,
		Example: `  bk-cli skills update my-skill --agent cursor
  bk-cli skills update my-skill --agent openclaw -g
  bk-cli skills update --agent cursor
  bk-cli --dry-run skills update --agent openclaw -g`,
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		for _, flag := range []string{"agent", "dir"} {
			if cmd.Flags().Changed(flag) {
				value, _ := cmd.Flags().GetString(flag)
				if strings.TrimSpace(value) == "" {
					return output.UserError("invalid_argument", "--"+flag+" cannot be empty", "")
				}
			}
		}
		if opts.dir != "" && (cmd.Flags().Changed("agent") || cmd.Flags().Changed("global")) {
			return output.UserError(
				"invalid_argument",
				"--dir cannot be combined with --agent or --global",
				"",
			)
		}
		target, err := installDirectory(skillInstallOptions{
			agent:  opts.agent,
			dir:    opts.dir,
			global: opts.global,
		})
		if err != nil {
			return err
		}
		dryRun := deps.IsDryRun != nil && deps.IsDryRun()
		if len(args) == 1 {
			return runSingleSkillUpdate(cmd, deps, target, args[0], opts, dryRun)
		}
		return runAllSkillsUpdate(cmd, deps, target, opts, dryRun)
	}
	cmd.Flags().StringVar(
		&opts.agent,
		"agent",
		"",
		"Target agent: codex, cursor, gemini-cli, github-copilot, claude-code or openclaw; default .agents/skills",
	)
	cmd.Flags().BoolVarP(&opts.global, "global", "g", false, "Use user scope instead of project scope")
	cmd.Flags().StringVar(&opts.dir, "dir", "", "Custom parent directory (exclusive with --agent/--global)")
	cmd.Flags().BoolVar(&opts.force, "force", false, "Overwrite locally modified or mismatched installations")
	systemcmd.AddCommonRequestFlagsWithoutBody(cmd, &opts.stage, &opts.headers)
	return cmd
}

func runSingleSkillUpdate(
	cmd *cobra.Command,
	deps systemcmd.BuildDeps,
	target, name string,
	opts skillUpdateOptions,
	dryRun bool,
) error {
	meta, err := skillpkg.ReadInstalled(target, name)
	if err != nil {
		return mapReadInstalledError(err, name)
	}
	source, err := skillsource.ParseStableID(meta.Source)
	if err != nil {
		return output.UserError("invalid_source", err.Error(), "Re-install with `bk-cli skills install <source>`")
	}
	if dryRun {
		return output.WriteCommandEnvelope(cmd, &output.Envelope{
			OK:     true,
			DryRun: true,
			Data: map[string]any{
				"source":          meta.Source,
				"name":            meta.Name,
				"current_version": meta.Version,
				"dir":             target,
				"path":            meta.Target,
				"mode":            "update",
			},
		})
	}
	data, err := performSingleSkillUpdate(cmd.Context(), deps, target, meta, source, opts, nil)
	if err != nil {
		return err
	}
	return output.WriteCommandEnvelope(cmd, output.SuccessData(data))
}

func runAllSkillsUpdate(
	cmd *cobra.Command,
	deps systemcmd.BuildDeps,
	target string,
	opts skillUpdateOptions,
	dryRun bool,
) error {
	installed, err := skillpkg.ListInstalled(target)
	if err != nil {
		return skillError(err, false)
	}
	if dryRun {
		plans := make([]map[string]any, 0, len(installed))
		for _, meta := range installed {
			plans = append(plans, map[string]any{
				"name":            meta.Name,
				"source":          meta.Source,
				"current_version": meta.Version,
				"path":            meta.Target,
			})
		}
		return output.WriteCommandEnvelope(cmd, &output.Envelope{
			OK:     true,
			DryRun: true,
			Data: map[string]any{
				"dir":     target,
				"mode":    "update",
				"targets": plans,
			},
		})
	}
	var (
		sharedRuntime *syslib.Runtime
		results       = make([]map[string]any, 0, len(installed))
		updated       int
		unchanged     int
		failed        int
	)
	for _, meta := range installed {
		source, parseErr := skillsource.ParseStableID(meta.Source)
		if parseErr != nil {
			failed++
			results = append(results, map[string]any{
				"name":   meta.Name,
				"source": meta.Source,
				"state":  "failed",
				"error":  parseErr.Error(),
			})
			continue
		}
		if (source.Kind == skillsource.KindAIDev || source.Kind == skillsource.KindHub) && sharedRuntime == nil {
			rt, rtErr := systemcmd.ResolveRuntime(deps)
			if rtErr != nil {
				failed++
				results = append(results, map[string]any{
					"name":   meta.Name,
					"source": meta.Source,
					"state":  "failed",
					"error":  rtErr.Error(),
				})
				continue
			}
			sharedRuntime = rt
		}
		item, updateErr := performSingleSkillUpdate(cmd.Context(), deps, target, meta, source, opts, sharedRuntime)
		if updateErr != nil {
			failed++
			entry := map[string]any{
				"name":             meta.Name,
				"source":           meta.Source,
				"previous_version": meta.Version,
				"state":            "failed",
				"error":            updateErr.Error(),
			}
			var cliErr *output.CLIError
			if errors.As(updateErr, &cliErr) {
				entry["error_code"] = cliErr.Code
				entry["error"] = cliErr.Message
			}
			results = append(results, entry)
			continue
		}
		if item["state"] == skillpkg.StatusUpdated {
			updated++
		} else {
			unchanged++
		}
		results = append(results, item)
	}
	env := output.SuccessData(map[string]any{
		"dir":       target,
		"mode":      "update",
		"updated":   updated,
		"unchanged": unchanged,
		"failed":    failed,
		"results":   results,
	})
	if failed > 0 {
		env.OK = false
	}
	return output.WriteCommandEnvelope(cmd, env)
}

func performSingleSkillUpdate(
	ctx context.Context,
	deps systemcmd.BuildDeps,
	target string,
	meta skillpkg.Metadata,
	source skillsource.Source,
	opts skillUpdateOptions,
	sharedRuntime *syslib.Runtime,
) (map[string]any, error) {
	pkg, version, err := acquireSkillPackageForUpdate(ctx, deps, meta.Name, source, opts, sharedRuntime)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pkg.Close() }()
	if pkg.Name != meta.Name {
		return nil, output.UserError(
			"source_mismatch",
			fmt.Sprintf("upstream package name %q does not match installed skill %q", pkg.Name, meta.Name),
			"Re-install explicitly with `bk-cli skills install`",
		)
	}
	res, err := pkg.Update(target, opts.force, meta.Source, version)
	if err != nil {
		return nil, mapUpdateError(err)
	}
	return map[string]any{
		"source":           meta.Source,
		"previous_version": meta.Version,
		"version":          version,
		"name":             res.Name,
		"hash":             res.Hash,
		"path":             res.Path,
		"files":            res.Files,
		"mode":             "update",
		"state":            res.Status,
		"overwritten":      res.Overwritten,
	}, nil
}

func acquireSkillPackageForUpdate(
	ctx context.Context,
	deps systemcmd.BuildDeps,
	installedName string,
	source skillsource.Source,
	opts skillUpdateOptions,
	sharedRuntime *syslib.Runtime,
) (*skillpkg.Package, string, error) {
	switch source.Kind {
	case skillsource.KindAIDev:
		rt, err := resolveOrReuseRuntime(deps, sharedRuntime)
		if err != nil {
			return nil, "", err
		}
		return acquireAIDevPackage(ctx, rt, source, opts.stage, opts.headers)
	case skillsource.KindHub:
		rt, err := resolveOrReuseRuntime(deps, sharedRuntime)
		if err != nil {
			return nil, "", err
		}
		return acquireMarketPackage(rt, source.Location, opts.stage, opts.headers)
	case skillsource.KindGitHub:
		if ctx == nil {
			ctx = context.Background()
		}
		checkout, err := skillsource.FetchGitHub(ctx, source)
		if err != nil {
			return nil, "", output.SystemError(
				"skill_source_error",
				err.Error(),
				"Check git installation, network and existing Git authentication",
			)
		}
		defer func() { _ = checkout.Cleanup() }()
		pkg, err := openInstallPackage(source, checkout.Directory, installedName)
		if err != nil {
			return nil, "", err
		}
		return pkg, checkout.Commit, nil
	default:
		pkg, err := openInstallPackage(source, source.Location, installedName)
		if err != nil {
			return nil, "", err
		}
		return pkg, "local", nil
	}
}

func resolveOrReuseRuntime(deps systemcmd.BuildDeps, shared *syslib.Runtime) (*syslib.Runtime, error) {
	if shared != nil {
		return shared, nil
	}
	return systemcmd.ResolveRuntime(deps)
}

func mapReadInstalledError(err error, name string) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return output.UserError(
			"skill_not_found",
			fmt.Sprintf("installed skill %q not found", name),
			"Install it first with `bk-cli skills install <source>`",
		)
	case errors.Is(err, skillpkg.ErrNotTracked):
		return output.UserError(
			"not_tracked",
			err.Error(),
			"Re-install with `bk-cli skills install <source> --force` to enable tracking",
		)
	case errors.Is(err, skillpkg.ErrInvalidPackage):
		return output.UserError("invalid_source", err.Error(), "Check .bk-cli-install.json in the skill directory")
	default:
		return skillError(err, false)
	}
}

func mapUpdateError(err error) error {
	switch {
	case errors.Is(err, skillpkg.ErrLocallyModified):
		return output.UserError(
			"locally_modified",
			err.Error(),
			"Review local changes and repeat with --force to overwrite",
		)
	case errors.Is(err, skillpkg.ErrSourceMismatch):
		return output.UserError(
			"source_mismatch",
			err.Error(),
			"Repeat with --force to replace the existing installation",
		)
	case errors.Is(err, skillpkg.ErrNotTracked):
		return output.UserError(
			"not_tracked",
			err.Error(),
			"Re-install with `bk-cli skills install <source> --force`",
		)
	default:
		return skillError(err, false)
	}
}
