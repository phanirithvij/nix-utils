package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// PackageItem represents one Nix package entry to verify.
type PackageItem struct {
	Name       string `json:"name"`
	Path       string `json:"path,omitempty"`
	System     string `json:"system,omitempty"`
	EvalFailed bool   `json:"evalFailed,omitempty"`
}

const teamEvalNix = `{
  source,
  team,
  systemsJson,
  showBroken ? false,
}:
let
  systems = builtins.fromJSON systemsJson;
  isTarball =
    builtins.substring 0 7 source == "http://"
    || builtins.substring 0 8 source == "https://";
  nixpkgsSrc = if isTarball then fetchTarball source else (/. + source);

  mkPkgs =
    system:
    import nixpkgsSrc {
      inherit system;
      config = {
        allowBroken = true;
        allowUnfree = false;
        allowAliases = false;
      };
    };

  mkPermPkgs =
    system:
    import nixpkgsSrc {
      inherit system;
      config = {
        allowBroken = true;
        allowUnfree = true;
        allowUnsupportedSystem = true;
        allowInsecurePredicate = _: true;
        allowAliases = false;
      };
    };

  basePkgs = mkPkgs (builtins.head systems);
  inherit (basePkgs) lib;

  myTeam =
    if !builtins.hasAttr team lib.teams then
      throw "Team '${team}' not found in lib.teams"
    else
      lib.teams.${team};

  isTeam =
    pkg:
    let
      res = builtins.tryEval (
        if builtins.hasAttr "teams" (pkg.meta or { }) then
          if builtins.isList pkg.meta.teams then
            builtins.elem myTeam pkg.meta.teams
          else
            myTeam == pkg.meta.teams
        else
          false
      );
    in
    res.success && res.value;

  isDeriv = pkg: (builtins.tryEval (lib.isDerivation pkg)).value or false;
  isPkgSet =
    pkg:
    (builtins.tryEval (lib.isAttrs pkg && (pkg.recurseForDerivations or false))).value or false;

  collectNames =
    prefix: set:
    lib.concatMap (
      name:
      let
        res = builtins.tryEval set.${name};
        pkg = if res.success then res.value else null;
        fullName = if prefix != null then "${prefix}.${name}" else name;
      in
      if pkg == null then
        [ ]
      else if isDeriv pkg then
        if isTeam pkg then [ fullName ] else [ ]
      else if isPkgSet pkg then
        collectNames fullName pkg
      else
        [ ]
    ) (lib.attrNames set);

  attrNames = collectNames null basePkgs;

  evalSystem =
    sys:
    let
      pkgs = if sys == builtins.head systems then basePkgs else mkPkgs sys;
      # Evaluated lazily only if policy eval fails on a transitive dependency.
      permPkgs = mkPermPkgs sys;
    in
    lib.concatMap (
      name:
      let
        parts = lib.splitString "." name;
        res = builtins.tryEval (lib.attrByPath parts null pkgs);
        pkg = if res.success then res.value else null;
        avail =
          pkg != null
          && ((builtins.tryEval (lib.meta.availableOn pkgs.stdenv.hostPlatform pkg)).value or false);
        broken = if avail then ((builtins.tryEval (pkg.meta.broken or false)).value or false) else true;
        unfree = if avail && !broken then ((builtins.tryEval (pkg.meta.unfree or false)).value or false) else false;
        brokenOk = showBroken || !broken;
        canEval = avail && brokenOk && !unfree;
        out =
          if canEval then
            builtins.tryEval pkg.outPath
          else
            { success = false; };
        permOut =
          if canEval && !out.success then
            let
              permRes = builtins.tryEval (lib.attrByPath parts null permPkgs);
            in
            if permRes.success && permRes.value != null then
              builtins.tryEval permRes.value.outPath
            else
              { success = false; }
          else
            { success = true; };
      in
      if out.success then
        [
          {
            inherit name;
            path = builtins.unsafeDiscardStringContext out.value;
            system = sys;
          }
        ]
      else if canEval && !permOut.success then
        [
          {
            inherit name;
            path = "";
            system = sys;
            evalFailed = true;
          }
        ]
      else
        [ ]
    ) attrNames;
in
{
  packages = lib.concatMap evalSystem systems;
}
`

// evaluateTeamPackages runs `nix eval` against source (URL or local nixpkgs path)
// and returns matching packages + store paths for each requested system.
func evaluateTeamPackages(ctx context.Context, source, team string, systems []string, showBroken bool) ([]PackageItem, error) {
	if len(systems) == 0 {
		return nil, nil
	}

	tmpFile, err := os.CreateTemp("", "hydra-build-status-eval-*.nix")
	if err != nil {
		return nil, fmt.Errorf("creating temp nix file: %w", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString(teamEvalNix); err != nil {
		tmpFile.Close()
		return nil, fmt.Errorf("writing temp nix file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, err
	}

	sysJSON, err := json.Marshal(systems)
	if err != nil {
		return nil, err
	}

	showBrokenNix := "false"
	if showBroken {
		showBrokenNix = "true"
	}

	args := []string{
		"eval", "--impure", "--json",
		"--file", tmpFile.Name(), "packages",
		"--argstr", "source", source,
		"--argstr", "team", team,
		"--argstr", "systemsJson", string(sysJSON),
		"--arg", "showBroken", showBrokenNix,
	}

	cmd := exec.CommandContext(ctx, "nix", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("nix eval failed for %s: %w\n%s", source, err, stderr.String())
	}

	var items []PackageItem
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("parsing nix eval JSON for %s: %w", source, err)
	}
	return items, nil
}

// loadPackagesFile reads JSON package specs in any supported format:
//   - ["pkg1", "pkg2"]
//   - [{"name": "pkg1", "path": "/nix/store/...", "system": "x86_64-linux"}]
//   - {"packages": [...]}
//   - {"pkg1": "/nix/store/..."}
func loadPackagesFile(filePath string) ([]PackageItem, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", filePath, err)
	}

	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", filePath, err)
	}

	if m, ok := raw.(map[string]any); ok {
		if inner, hasPkgs := m["packages"]; hasPkgs {
			raw = inner
		}
	}

	var items []PackageItem
	switch v := raw.(type) {
	case []any:
		for _, elem := range v {
			switch e := elem.(type) {
			case string:
				if e != "" {
					items = append(items, PackageItem{Name: e})
				}
			case map[string]any:
				item := PackageItem{
					Name:   firstString(e, "name", "pname", "attr"),
					Path:   firstString(e, "path", "storePath", "out", "outPath"),
					System: firstString(e, "system", "platform"),
				}
				if item.Name != "" {
					items = append(items, item)
				}
			}
		}
	case map[string]any:
		for name, val := range v {
			switch typed := val.(type) {
			case string:
				items = append(items, PackageItem{Name: name, Path: typed})
			case map[string]any:
				items = append(items, PackageItem{
					Name:   name,
					Path:   firstString(typed, "path", "storePath", "out", "outPath"),
					System: firstString(typed, "system", "platform"),
				})
			default:
				items = append(items, PackageItem{Name: name})
			}
		}
	default:
		return nil, fmt.Errorf("unexpected JSON root type in %s", filePath)
	}

	return items, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// packagesForEvaluatedPlatform filters Nix-evaluated results to entries belonging
// to the target platform (ignoring packages unavailable on that platform).
func packagesForEvaluatedPlatform(items []PackageItem, platform string) []PackageItem {
	var result []PackageItem
	seen := make(map[string]bool)
	for _, item := range items {
		if item.System != "" && item.System != platform {
			continue
		}
		if !seen[item.Name] {
			seen[item.Name] = true
			result = append(result, item)
		}
	}
	return result
}

// packagesForPlatform deduplicates JSON file entries for a target platform,
// keeping store paths only when their system matches (or is unspecified).
func packagesForPlatform(items []PackageItem, platform string) []PackageItem {
	byName := make(map[string]PackageItem, len(items))
	var order []string

	for _, item := range items {
		if existing, seen := byName[item.Name]; !seen {
			order = append(order, item.Name)
			if item.System != "" && item.System != platform {
				byName[item.Name] = PackageItem{Name: item.Name}
			} else {
				byName[item.Name] = item
			}
		} else if item.System == platform && item.Path != "" {
			existing.Path = item.Path
			existing.System = item.System
			byName[item.Name] = existing
		}
	}

	result := make([]PackageItem, 0, len(order))
	for _, name := range order {
		result = append(result, byName[name])
	}
	return result
}
