package manifest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

// LoadManifest reads a single YAML file or all .yaml/.yml files in a directory
// and routes every document into its corresponding deployment bucket.
func LoadManifest(inputPath string) (*ParsedManifest, error) {
	filePaths, err := collectYAMLFilePaths(inputPath)
	if err != nil {
		return nil, err
	}

	parsed := &ParsedManifest{}

	for _, filePath := range filePaths {
		if err := parseSingleYAMLFile(filePath, parsed); err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", filePath, err)
		}
	}

	return parsed, nil
}

func collectYAMLFilePaths(inputPath string) ([]string, error) {
	fileInfo, err := os.Stat(inputPath)
	if err != nil {
		return nil, fmt.Errorf("unable to access path %s: %w", inputPath, err)
	}

	if !fileInfo.IsDir() {
		return []string{inputPath}, nil
	}

	entries, err := os.ReadDir(inputPath)
	if err != nil {
		return nil, fmt.Errorf("unable to read directory %s: %w", inputPath, err)
	}

	var yamlPaths []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		lowerName := strings.ToLower(entry.Name())
		if strings.HasSuffix(lowerName, ".yaml") || strings.HasSuffix(lowerName, ".yml") {
			yamlPaths = append(yamlPaths, filepath.Join(inputPath, entry.Name()))
		}
	}

	sort.Strings(yamlPaths)
	if len(yamlPaths) == 0 {
		return nil, fmt.Errorf("no .yaml or .yml files found in directory %s", inputPath)
	}

	return yamlPaths, nil
}

func parseSingleYAMLFile(filePath string, parsed *ParsedManifest) error {
	fileHandle, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer fileHandle.Close()

	decoder := yaml.NewDecoder(fileHandle)
	documentIndex := 0

	for {
		var documentNode yaml.Node
		err := decoder.Decode(&documentNode)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("document %d decode error: %w", documentIndex, err)
		}
		documentIndex++

		// Skip empty or comment-only YAML documents
		if documentNode.Kind == 0 || len(documentNode.Content) == 0 || documentNode.Content[0].Tag == "!!null" {
			continue
		}

		if err := routeDocumentNode(&documentNode, parsed, documentIndex); err != nil {
			return fmt.Errorf("document %d validation error: %w", documentIndex, err)
		}
	}

	return nil
}

func routeDocumentNode(documentNode *yaml.Node, parsed *ParsedManifest, documentIndex int) error {
	var header documentHeader
	if err := documentNode.Decode(&header); err != nil {
		return fmt.Errorf("failed to inspect document header: %w", err)
	}

	// A document is either a declarative kind or a native cephadm service spec, never both.
	if header.Kind != "" && header.ServiceType != "" {
		return fmt.Errorf("document declares both kind=%q and service_type=%q; it must be one or the other", header.Kind, header.ServiceType)
	}

	// Route native cephadm orchestrator specs (documents with service_type and no kind)
	if header.ServiceType != "" {
		rawYAML, err := yaml.Marshal(documentNode)
		if err != nil {
			return fmt.Errorf("failed to serialize orchestrator spec: %w", err)
		}

		serviceName := header.ServiceType
		if header.ServiceID != "" {
			serviceName = fmt.Sprintf("%s.%s", header.ServiceType, header.ServiceID)
		}

		orchDoc := OrchestratorDocument{
			ServiceType:    header.ServiceType,
			ServiceID:      header.ServiceID,
			ServiceName:    serviceName,
			Hostname:       header.Hostname,        // set only for host specs
			PlacementCount: header.Placement.Count, // 0 if omitted; readiness check uses cephadm's status.size
			RawYAML:        rawYAML,
		}

		if header.ServiceType == "host" {
			parsed.HostSpecs = append(parsed.HostSpecs, orchDoc)
		} else {
			parsed.ServiceSpecs = append(parsed.ServiceSpecs, orchDoc)
		}
		return nil
	}

	// Route declarative resource kinds (ClusterSpec and later additions)
	switch header.Kind {
	case "ClusterSpec":
		if parsed.ClusterSpec != nil {
			return fmt.Errorf("multiple ClusterSpec documents found; only one is allowed")
		}
		var clusterSpec ClusterSpec
		if err := documentNode.Decode(&clusterSpec); err != nil {
			return fmt.Errorf("invalid ClusterSpec: %w", err)
		}
		if clusterSpec.Spec.FSID == "" {
			return fmt.Errorf("ClusterSpec requires spec.fsid")
		}
		if err := registerAndValidateFSID(parsed, clusterSpec.Spec.FSID); err != nil {
			return err
		}
		parsed.ClusterSpec = &clusterSpec

	case "":
		return fmt.Errorf("unsupported document: it has neither a recognized kind nor a service_type")

	default:
		// Any other kind is a generic declarative resource. The core parser does not
		// interpret it; a registered resource provider claims and validates it later.
		rawYAML, err := yaml.Marshal(documentNode)
		if err != nil {
			return fmt.Errorf("failed to serialize %q resource: %w", header.Kind, err)
		}
		parsed.Resources = append(parsed.Resources, RawResource{
			Kind:     header.Kind,
			DocIndex: documentIndex,
			RawYAML:  rawYAML,
		})
	}

	return nil
}

func registerAndValidateFSID(parsed *ParsedManifest, fsid string) error {
	trimmedFSID := strings.TrimSpace(fsid)
	if trimmedFSID == "" {
		return nil
	}
	if parsed.TargetFSID == "" {
		parsed.TargetFSID = trimmedFSID
		return nil
	}
	if parsed.TargetFSID != trimmedFSID {
		return fmt.Errorf("conflicting cluster FSIDs detected: %q vs %q", parsed.TargetFSID, trimmedFSID)
	}
	return nil
}
