package config

import (
	"bytes"
	"fmt"
	"os"

	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

// AddOrUpdateProvider modifies the raw YAML AST to preserve comments and layout while intelligently injecting or updating a provider.
// It guarantees the output does not obliterate YAML whitespace comments that manual serialization typically destroys.
func AddOrUpdateProvider(path string, key string, p provider.ProviderConfig) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.IsNotExist(err) {
		data = []byte("default_provider: \"\"\nproviders:\n")
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("failed to parse existing config: %w", err)
	}

	if len(doc.Content) == 0 {
		doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{
			{Kind: yaml.MappingNode},
		}})
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("root of config is not a mapping node")
	}

	var provKeyNode, provValNode *yaml.Node
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "providers" {
			provKeyNode = root.Content[i]
			provValNode = root.Content[i+1]
			break
		}
	}

	if provValNode == nil {
		provKeyNode = &yaml.Node{Kind: yaml.ScalarNode, Value: "providers"}
		provValNode = &yaml.Node{Kind: yaml.MappingNode}
		root.Content = append(root.Content, provKeyNode, provValNode)
	}

	// Create mapping for the specific provider
	newProvValNode := &yaml.Node{Kind: yaml.MappingNode}
	if p.Name != "" && p.Name != key {
		newProvValNode.Content = append(newProvValNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "name"}, &yaml.Node{Kind: yaml.ScalarNode, Value: p.Name})
	}
	if p.Type != "" {
		newProvValNode.Content = append(newProvValNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "type"}, &yaml.Node{Kind: yaml.ScalarNode, Value: p.Type})
	}
	if p.BaseURL != "" {
		newProvValNode.Content = append(newProvValNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "base_url"}, &yaml.Node{Kind: yaml.ScalarNode, Value: p.BaseURL})
	}
	if p.APIKey != "" {
		newProvValNode.Content = append(newProvValNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "api_key"}, &yaml.Node{Kind: yaml.ScalarNode, Value: p.APIKey})
	}
	if p.Model != "" {
		newProvValNode.Content = append(newProvValNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "model"}, &yaml.Node{Kind: yaml.ScalarNode, Value: p.Model})
	}

	// Try updating existing
	replaced := false
	for i := 0; i < len(provValNode.Content); i += 2 {
		if provValNode.Content[i].Value == key {
			provValNode.Content[i+1] = newProvValNode
			replaced = true
			break
		}
	}

	if !replaced {
		provValNode.Content = append(provValNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, newProvValNode)

		// Let's set default provider if none exists yet dynamically safely
		foundDefault := false
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Value == "default_provider" && root.Content[i+1].Value != "" {
				foundDefault = true
				break
			}
		}
		if !foundDefault {
			// Prepend default provider at the top gracefully
			root.Content = append([]*yaml.Node{
				{Kind: yaml.ScalarNode, Value: "default_provider"},
				{Kind: yaml.ScalarNode, Value: key},
			}, root.Content...)
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("failed encoding yaml: %w", err)
	}

	return os.WriteFile(path, buf.Bytes(), 0644)
}

// RemoveProvider modifies the yaml securely pruning a sub-provider while retaining sibling map alignments mapping securely.
func RemoveProvider(path string, key string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err // file doesn't exist anyways
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}

	root := doc.Content[0]
	var provValNode *yaml.Node
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "providers" {
			provValNode = root.Content[i+1]
			break
		}
	}

	if provValNode != nil {
		for i := 0; i < len(provValNode.Content); i += 2 {
			if provValNode.Content[i].Value == key {
				// Remove the key & value block exactly
				provValNode.Content = append(provValNode.Content[:i], provValNode.Content[i+2:]...)
				break
			}
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	enc.Encode(&doc)
	return os.WriteFile(path, buf.Bytes(), 0644)
}
