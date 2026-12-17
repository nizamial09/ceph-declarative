package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type documentHeader struct {
	Kind        string `yaml:"kind"`
	ServiceType string `yaml:"service_type"`
	ServiceID   string `yaml:"service_id"`
	Hostname    string `yaml:"hostname"`
	ClusterFSID string `yaml:"cluster_fsid"`
	Placement   struct {
		Count int `yaml:"count"`
	} `yaml:"placement"`
}

// uuidPattern matches a canonical 8-4-4-4-12 hex UUID (case-insensitive).
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// NormalizeFSID trims and lowercases an FSID so comparisons across sources (manifest, --fsid,
// ClusterRef) are case-insensitive and run-state keying is stable.
func NormalizeFSID(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// ValidateUUID returns the normalized UUID or an error if raw is not a valid UUID.
func ValidateUUID(raw string) (string, error) {
	normalized := NormalizeFSID(raw)
	if normalized == "" {
		return "", fmt.Errorf("FSID is empty")
	}
	if !uuidPattern.MatchString(normalized) {
		return "", fmt.Errorf("%q is not a valid UUID", raw)
	}
	return normalized, nil
}

// LoadManifest reads a single YAML file or every .yaml/.yml file in a directory and routes each
// document into its deployment bucket. It is a convenience wrapper over LoadManifests.
func LoadManifest(inputPath string) (*ParsedManifest, error) {
	return LoadManifests([]string{inputPath})
}

// LoadManifests reads and merges one or more inputs — each a regular YAML file or a directory of
// YAML files — into a single ParsedManifest. Directories are walked in deterministic lexical order;
// resolved file paths are deduplicated while preserving first-seen order. Every parsed item carries
// the SourceFile it came from, and validation errors name the file when more than one file (or any
// directory) was loaded.
func LoadManifests(inputPaths []string) (*ParsedManifest, error) {
	files, err := collectInputFiles(inputPaths)
	if err != nil {
		return nil, err
	}

	state := &parseState{
		parsed:    &ParsedManifest{},
		multiFile: len(files) > 1 || anyFromDirectory(files),
	}

	for _, file := range files {
		if err := state.parseFile(file); err != nil {
			return nil, err
		}
	}

	return state.parsed, nil
}

// resolvedFile is one YAML file to parse: absPath is used to read and deduplicate; displayPath is
// the shorter, operator-facing path used in errors and stored as SourceFile.
type resolvedFile struct {
	absPath     string
	displayPath string
	fromDir     bool
}

func anyFromDirectory(files []resolvedFile) bool {
	for _, file := range files {
		if file.fromDir {
			return true
		}
	}
	return false
}

// collectInputFiles resolves every input path (file or directory) into an ordered, deduplicated
// list of YAML files.
func collectInputFiles(inputPaths []string) ([]resolvedFile, error) {
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("no manifest paths provided")
	}

	var files []resolvedFile
	seen := make(map[string]bool)
	appendFile := func(file resolvedFile) {
		if seen[file.absPath] {
			return
		}
		seen[file.absPath] = true
		files = append(files, file)
	}

	for _, inputPath := range inputPaths {
		info, err := os.Stat(inputPath)
		if err != nil {
			return nil, fmt.Errorf("unable to access path %s: %w", inputPath, err)
		}

		if !info.IsDir() {
			abs, err := filepath.Abs(inputPath)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve path %s: %w", inputPath, err)
			}
			appendFile(resolvedFile{absPath: filepath.Clean(abs), displayPath: filepath.Clean(inputPath)})
			continue
		}

		dirFiles, err := collectDirectoryFiles(inputPath)
		if err != nil {
			return nil, err
		}
		for _, file := range dirFiles {
			appendFile(file)
		}
	}

	return files, nil
}

// collectDirectoryFiles walks a directory in lexical order and returns its .yaml/.yml files,
// skipping hidden files and hidden directories. It errors if the directory contains no YAML files.
func collectDirectoryFiles(dir string) ([]resolvedFile, error) {
	var files []resolvedFile
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := entry.Name()
		if entry.IsDir() {
			// Skip hidden directories entirely (but never the input dir itself, even if its
			// own name begins with a dot).
			if path != dir && strings.HasPrefix(name, ".") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		if !hasYAMLExtension(name) {
			return nil
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("failed to resolve path %s: %w", path, err)
		}
		display := path
		if rel, relErr := filepath.Rel(dir, path); relErr == nil {
			display = rel
		}
		files = append(files, resolvedFile{absPath: filepath.Clean(abs), displayPath: display, fromDir: true})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("unable to read directory %s: %w", dir, err)
	}
	// WalkDir already visits lexically, but sort defensively so order is guaranteed.
	sort.Slice(files, func(i, j int) bool { return files[i].displayPath < files[j].displayPath })
	if len(files) == 0 {
		return nil, fmt.Errorf("no .yaml or .yml files found in directory %s", dir)
	}
	return files, nil
}

func hasYAMLExtension(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
}

// parseState accumulates the merged manifest and the source metadata needed for clear
// cross-file conflict errors.
type parseState struct {
	parsed    *ParsedManifest
	multiFile bool

	clusterSpecSource string // label of the single allowed ClusterSpec
	fsidValue         string // normalized target FSID shared across all documents
	fsidSource        string // label of the first document that declared the FSID
}

// docLabel renders a stable, operator-facing reference to a document. When more than one file (or a
// directory) was loaded it includes the source file; otherwise it is the bare document position.
func (st *parseState) docLabel(display string, docIndex int) string {
	if st.multiFile {
		return fmt.Sprintf("%s (document %d)", display, docIndex)
	}
	return fmt.Sprintf("document %d", docIndex)
}

func (st *parseState) parseFile(file resolvedFile) error {
	fileHandle, err := os.Open(file.absPath)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", file.displayPath, err)
	}
	defer fileHandle.Close()

	decoder := yaml.NewDecoder(fileHandle)
	documentIndex := 0

	for {
		var documentNode yaml.Node
		decodeErr := decoder.Decode(&documentNode)
		if errors.Is(decodeErr, io.EOF) {
			break
		}
		if decodeErr != nil {
			return fmt.Errorf("%s: decode error: %w", st.docLabel(file.displayPath, documentIndex+1), decodeErr)
		}
		documentIndex++

		// Skip empty or comment-only YAML documents.
		if documentNode.Kind == 0 || len(documentNode.Content) == 0 || documentNode.Content[0].Tag == "!!null" {
			continue
		}

		if err := st.routeDocumentNode(&documentNode, file.displayPath, documentIndex); err != nil {
			return err
		}
	}

	return nil
}

func (st *parseState) routeDocumentNode(documentNode *yaml.Node, display string, documentIndex int) error {
	label := st.docLabel(display, documentIndex)

	var header documentHeader
	if err := documentNode.Decode(&header); err != nil {
		return fmt.Errorf("%s: failed to inspect document header: %w", label, err)
	}

	// A document is either a declarative kind or a native cephadm service spec, never both.
	if header.Kind != "" && header.ServiceType != "" {
		return fmt.Errorf("%s: declares both kind=%q and service_type=%q; it must be one or the other", label, header.Kind, header.ServiceType)
	}

	// Route native cephadm orchestrator specs (documents with service_type and no kind).
	if header.ServiceType != "" {
		rawYAML, err := yaml.Marshal(documentNode)
		if err != nil {
			return fmt.Errorf("%s: failed to serialize orchestrator spec: %w", label, err)
		}

		serviceName := header.ServiceType
		if header.ServiceID != "" {
			serviceName = fmt.Sprintf("%s.%s", header.ServiceType, header.ServiceID)
		}

		orchDoc := OrchestratorDocument{
			ServiceType:    header.ServiceType,
			ServiceID:      header.ServiceID,
			ServiceName:    serviceName,
			Hostname:       header.Hostname,
			PlacementCount: header.Placement.Count,
			RawYAML:        rawYAML,
			SourceFile:     display,
		}

		if header.ServiceType == "host" {
			st.parsed.HostSpecs = append(st.parsed.HostSpecs, orchDoc)
		} else {
			st.parsed.ServiceSpecs = append(st.parsed.ServiceSpecs, orchDoc)
		}
		return nil
	}

	switch header.Kind {
	case "ClusterSpec":
		if st.parsed.ClusterSpec != nil {
			return fmt.Errorf("%s: multiple ClusterSpec documents found (first declared at %s); only one is allowed", label, st.clusterSpecSource)
		}
		var clusterSpec ClusterSpec
		if err := strictDecode(documentNode, &clusterSpec); err != nil {
			return fmt.Errorf("%s: invalid ClusterSpec: %w", label, err)
		}
		if strings.TrimSpace(clusterSpec.Spec.FSID) == "" {
			return fmt.Errorf("%s: ClusterSpec requires spec.fsid", label)
		}
		if err := st.registerFSID(clusterSpec.Spec.FSID, label); err != nil {
			return err
		}
		st.clusterSpecSource = label
		st.parsed.ClusterSpec = &clusterSpec

	case "ClusterRef":
		var clusterRef ClusterRef
		if err := strictDecode(documentNode, &clusterRef); err != nil {
			return fmt.Errorf("%s: invalid ClusterRef: %w", label, err)
		}
		normalized, err := ValidateUUID(clusterRef.Spec.FSID)
		if err != nil {
			return fmt.Errorf("%s: ClusterRef has invalid spec.fsid: %w", label, err)
		}
		if err := st.registerFSID(normalized, label); err != nil {
			return err
		}

	case "":
		return fmt.Errorf("%s: unsupported document: it has neither a recognized kind nor a service_type", label)

	default:
		// Any other kind is a generic declarative resource. The core parser does not interpret it;
		// a registered resource provider claims and validates it later.
		rawYAML, err := yaml.Marshal(documentNode)
		if err != nil {
			return fmt.Errorf("%s: failed to serialize %q resource: %w", label, header.Kind, err)
		}
		st.parsed.Resources = append(st.parsed.Resources, RawResource{
			Kind:       header.Kind,
			DocIndex:   documentIndex,
			RawYAML:    rawYAML,
			SourceFile: display,
		})
	}

	return nil
}

// registerFSID records the normalized target FSID and rejects any later document that disagrees,
// naming both conflicting sources.
func (st *parseState) registerFSID(rawFSID, sourceLabel string) error {
	normalized := NormalizeFSID(rawFSID)
	if normalized == "" {
		return nil
	}
	if st.fsidValue == "" {
		st.fsidValue = normalized
		st.fsidSource = sourceLabel
		st.parsed.TargetFSID = normalized
		return nil
	}
	if st.fsidValue != normalized {
		return fmt.Errorf("conflicting cluster FSIDs: %s declares %q but %s declares %q",
			st.fsidSource, st.fsidValue, sourceLabel, normalized)
	}
	return nil
}

// strictDecode decodes a YAML node into target with KnownFields enabled, so an unknown or
// misspelled field fails fast instead of being silently ignored.
func strictDecode(node *yaml.Node, target any) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	return decoder.Decode(target)
}
