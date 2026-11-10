package plugins

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/taikuri-infra/observer/internal/manifest"
)

// safeRelPathRe allows only characters that cannot alter shell parsing, so
// auto-detected repo directory names are safe to interpolate into the tab
// commands below (which the runner executes via `sh -c`). A hostile repo could
// otherwise ship a directory named e.g. `$(…)` or `;rm -rf ~` and get code
// execution at `init`/analysis time.
var safeRelPathRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// filterSafeRel drops any detected path with shell metacharacters, whitespace,
// or "..". Real source directories are always within the allowed charset;
// anything else is pathological (or hostile) and is skipped.
func filterSafeRel(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" && safeRelPathRe.MatchString(p) && !strings.Contains(p, "..") {
			out = append(out, p)
		}
	}
	return out
}

// DefaultTabs detects repo's structure and returns observer's built-in tab
// set, kept deliberately LEAN (5 kinds): Overview, Service map (Go package
// dependency map — 2nd, right after Overview), Changes (the same map with
// packages that differ vs base highlighted), Database (per detected SQL
// migrations dir, ER canvas), and Hotspots (churn).
//
// Intentionally NOT emitted (removed 2026-11): the per-main-package "Call
// graph" tabs and the per-frontend-package "Frontend deps" tabs. A
// function-level call graph for a whole binary is a dense hairball that
// rarely answers a real question the package Service map doesn't already
// answer at a readable altitude, and it fanned out to one tab PER main
// (cmd/server, cmd/retention-sweeper, and one-shot scripts/ tools) — pure
// sidebar clutter that also required go-callvis/depcruise to be installed
// or the tab just errored. The generators themselves (gen callgraphmodel /
// gen frontendmodel) stay in the CLI for anyone who wants to run one by
// hand; they're simply no longer scaffolded as default tabs.
//
// Module detection walks repo up to depth 3 (skipping node_modules/vendor/
// .git) for nested go.mod files. Migrations directories are then searched
// for within each detected Go module's own subtree (any depth — e.g.
// servicePlus's tenant_migrations lives 4 levels under its services/api Go
// module).
func DefaultTabs(repo string) ([]manifest.Tab, error) {
	goModules, err := findModuleDirs(repo, "go.mod", 3)
	if err != nil {
		return nil, fmt.Errorf("detect go modules: %w", err)
	}
	goModules = filterSafeRel(goModules)

	// Service map is the 2nd sidebar tab — right after Overview, before
	// Changes — so the canvas map is the first thing anyone clicks into
	// after the landing page.
	tabs := []manifest.Tab{overviewTab()}
	tabs = append(tabs, serviceMapTabs(goModules)...)
	tabs = append(tabs, changesTab(goModules))

	var migrationsDirs []string
	for _, mod := range goModules {
		found, err := findMigrationsDirs(filepath.Join(repo, mod))
		if err != nil {
			return nil, fmt.Errorf("detect migrations under %s: %w", mod, err)
		}
		for _, d := range found {
			migrationsDirs = append(migrationsDirs, filepath.ToSlash(filepath.Join(mod, d)))
		}
	}
	sort.Strings(migrationsDirs)
	migrationsDirs = filterSafeRel(migrationsDirs)

	tabs = append(tabs, databaseTabs(migrationsDirs)...)
	tabs = append(tabs, hotspotsTab())

	return tabs, nil
}

func overviewTab() manifest.Tab {
	return manifest.Tab{
		Name:     "Overview",
		Kind:     manifest.KindGenerator,
		Command:  "observer gen overview --out obs-data/index.md",
		Output:   "index.md",
		Renderer: "markdown",
	}
}

// changesTab is the "Changes" tab: on a repo with at least one detected Go
// module, it's a canvas service map (gen.ChangedGraphModel, via `observer
// gen changedgraph`) with changed packages highlighted — the first
// detected Go module is used (matching serviceMapTabs/goCallGraphTabs,
// which likewise don't disambiguate across multiple modules for a single
// shared tab). Repos with no Go module fall back to the original markdown
// diffstat report, since the highlighted map has nothing to draw without
// package nodes.
func changesTab(goModules []string) manifest.Tab {
	if len(goModules) == 0 {
		return manifest.Tab{
			Name:     "Changes",
			Kind:     manifest.KindGenerator,
			Command:  "observer gen changes --base main --out obs-data/changes.md",
			Output:   "changes.md",
			Renderer: "markdown",
		}
	}
	mod := goModules[0]
	const out = "changes-map.json"
	return manifest.Tab{
		Name:     "Changes",
		Kind:     manifest.KindGenerator,
		Command:  fmt.Sprintf("observer gen changedgraph --dir '%s' --base main --out 'obs-data/%s'", mod, out),
		Output:   out,
		Renderer: "map",
	}
}

// databaseTabs renders the ER model on the canvas map (tables as "table"
// nodes, foreign keys as edges) via `observer gen er --json-out`, which
// reuses the same CREATE TABLE parse that also writes the mermaid/DBML
// artifacts (still produced, just no longer what the tab renders).
func databaseTabs(migrationsDirs []string) []manifest.Tab {
	var tabs []manifest.Tab
	for _, dir := range migrationsDirs {
		mmd := outputName("er.mmd", filepath.Base(dir), len(migrationsDirs))
		dbml := outputName("er.dbml", filepath.Base(dir), len(migrationsDirs))
		jsonOut := outputName("er-map.json", filepath.Base(dir), len(migrationsDirs))
		tabs = append(tabs, manifest.Tab{
			Name: tabName("Database", filepath.Base(dir), len(migrationsDirs)),
			Kind: manifest.KindGenerator,
			Command: fmt.Sprintf(
				"observer gen er --migrations '%s' --out 'obs-data/%s' --dbml-out 'obs-data/%s' --json-out 'obs-data/%s'",
				dir, mmd, dbml, jsonOut,
			),
			Output:   jsonOut,
			Renderer: "map",
		})
	}
	return tabs
}

// serviceMapTabs is native (observer gen graphmodel) — one per detected Go
// module; it replaces the old DOT-rendered "Go deps" tab. No Dir is set:
// graphmodel needs the true repo root (to anchor obs-data/hotspots.json and
// each node's location.path), so the command runs from the repo root and
// passes --dir itself.
func serviceMapTabs(goModules []string) []manifest.Tab {
	var tabs []manifest.Tab
	for _, mod := range goModules {
		out := outputName("map.json", mod, len(goModules))
		tabs = append(tabs, manifest.Tab{
			Name:     tabName("Service map", mod, len(goModules)),
			Kind:     manifest.KindGenerator,
			Command:  fmt.Sprintf("observer gen graphmodel --dir '%s' --out 'obs-data/%s'", mod, out),
			Output:   out,
			Renderer: "map",
		})
	}
	return tabs
}

func hotspotsTab() manifest.Tab {
	return manifest.Tab{
		Name:     "Hotspots",
		Kind:     manifest.KindGenerator,
		Command:  "observer gen hotspots --out obs-data/hotspots.json",
		Output:   "hotspots.json",
		Renderer: "table",
	}
}
