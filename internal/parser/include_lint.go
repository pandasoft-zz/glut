package parser

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// LintLocalIncludes checks the local files in the workspace used by the run.
func LintLocalIncludes(filePath, repoRoot, pipelineYAML string) []LintError {
	var pipeline yaml.Node
	if err := yaml.Unmarshal([]byte(pipelineYAML), &pipeline); err != nil {
		return []LintError{{File: filePath, Level: LevelError, Message: fmt.Sprintf("read pipeline includes: %v", err)}}
	}
	return lintLocalIncludes(filePath, repoRoot, &pipeline)
}

func lintLocalIncludes(filePath, repoRoot string, pipeline *yaml.Node) []LintError {
	if pipeline == nil {
		return nil
	}
	if _, ok := topLevelValue(documentRoot(pipeline), "include"); !ok {
		return nil
	}

	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return []LintError{{File: filePath, Level: LevelError, Message: fmt.Sprintf("open include root: %v", err)}}
	}
	defer root.Close()

	var issues []LintError
	visited := make(map[string]bool)
	var check func(source string, document *yaml.Node)
	check = func(source string, document *yaml.Node) {
		includes, ok := topLevelValue(documentRoot(document), "include")
		if !ok {
			return
		}
		includes = resolveAlias(includes)
		entries := []*yaml.Node{includes}
		if includes.Kind == yaml.SequenceNode {
			entries = includes.Content
		}

		for _, entry := range entries {
			name, inputs := staticLocalInclude(entry)
			if name == "" {
				continue
			}
			report := func(message string) {
				line := entry.Line
				if source != "" {
					message = fmt.Sprintf("in %s:%d: %s", source, line, message)
					line = 0
				}
				issues = append(issues, LintError{File: filePath, Line: line, Level: LevelError, Message: message})
			}
			paths, err := localIncludePaths(root.FS(), name)
			if err != nil {
				report(fmt.Sprintf("find local include %q: %v", name, err))
				continue
			}
			for _, path := range paths {
				data, err := root.ReadFile(path)
				if errors.Is(err, fs.ErrNotExist) {
					// A setup command can create the file before the run.
					continue
				}
				if err != nil {
					report(fmt.Sprintf("read local include %q: %v", path, err))
					continue
				}
				docs, err := decodeDocuments(data)
				if err != nil {
					report(fmt.Sprintf("parse local include %q: %v", path, err))
					continue
				}
				var specInputs *yaml.Node
				if len(docs) > 0 {
					spec, _ := topLevelValue(documentRoot(docs[0]), "spec")
					specInputs, _ = topLevelValue(resolveAlias(spec), "inputs")
				}
				checkIncludeInputs(path, inputs, specInputs, report)

				// Each include passes its own inputs. Only the nested scan is shared.
				if !visited[path] {
					visited[path] = true
					for _, doc := range docs {
						check(path, doc)
					}
				}
			}
		}
	}
	check("", pipeline)
	return issues
}

func staticLocalInclude(entry *yaml.Node) (string, *yaml.Node) {
	entry = resolveAlias(entry)
	local := entry
	var inputs *yaml.Node
	if entry.Kind == yaml.MappingNode {
		// Skip includes that depend on pipeline context.
		if _, conditional := topLevelValue(entry, "rules"); conditional {
			return "", nil
		}
		local, _ = topLevelValue(entry, "local")
		inputs, _ = topLevelValue(entry, "inputs")
	}
	local = resolveAlias(local)
	if local == nil || local.ShortTag() != "!!str" || strings.Contains(local.Value, "$") {
		return "", nil
	}
	path := strings.TrimPrefix(local.Value, "/")
	if !fs.ValidPath(path) || path == "." || strings.HasPrefix(path, "http:") || strings.HasPrefix(path, "https:") {
		return "", nil
	}
	return path, resolveAlias(inputs)
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func localIncludePaths(root fs.FS, name string) ([]string, error) {
	if !strings.Contains(name, "*") {
		return []string{name}, nil
	}
	// GitLab lets ** cross directories. A single * stays in one directory.
	pattern := strings.ReplaceAll(regexp.QuoteMeta(name), `\*\*`, ".*")
	pattern = strings.ReplaceAll(pattern, `\*`, "[^/]*")
	matcher, err := regexp.Compile("^" + pattern + "$")
	if err != nil {
		return nil, err
	}
	var paths []string
	err = fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return fs.SkipDir
		}
		if !entry.IsDir() && matcher.MatchString(path) {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

func checkIncludeInputs(path string, passed, declared *yaml.Node, report func(string)) {
	var provided map[string]any
	if passed != nil && passed.Decode(&provided) != nil {
		return
	}

	var specs map[string]map[string]any
	if declared != nil && declared.Decode(&specs) != nil {
		return
	}
	var messages []string
	for name := range provided {
		if _, ok := specs[name]; !ok {
			messages = append(messages, fmt.Sprintf("local include %q: unknown input %q", path, name))
		}
	}
	for name, spec := range specs {
		_, hasDefault := spec["default"]
		_, supplied := provided[name]
		if !hasDefault && !supplied {
			messages = append(messages, fmt.Sprintf("local include %q: missing required input %q", path, name))
		}
	}
	sort.Strings(messages)
	for _, message := range messages {
		report(message)
	}
}
