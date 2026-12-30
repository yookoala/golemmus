package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

// SessionRuleInput describes one session.rules entry. Match entries with only
// ID set use Scheme A; entries with Provider or ProviderType use Scheme B.
type SessionRuleInput struct {
	Match     []CompactionMatch
	Auto      *bool
	Threshold string
}

// ParseBytes parses and validates an in-memory config.yaml document.
func ParseBytes(data []byte) (*Config, error) {
	defaultKeep := DefaultBackupPolicy().Keep
	cfg := Config{
		Database: DatabaseConfig{BackupInterval: DefaultBackupPolicy().Interval.String(), BackupKeep: &defaultKeep},
		Session:  SessionConfig{Retention: "30d"},
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if _, err := cfg.BackupPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.SessionPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.EnterKeyMode(); err != nil {
		return nil, err
	}
	if _, err := cfg.HubMode(); err != nil {
		return nil, err
	}
	if _, err := cfg.CatalogPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.LazyLoadPolicy(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateMCP(); err != nil {
		return nil, err
	}
	for name := range cfg.Hub.Remotes {
		if err := ValidateRemotePresetName(name); err != nil {
			return nil, fmt.Errorf("hub.remotes: %w", err)
		}
	}
	if err := cfg.validateExecutorEnv(); err != nil {
		return nil, err
	}
	for key, providerConfig := range cfg.Providers {
		if err := providerConfig.ValidateReasoningRetention(); err != nil {
			return nil, fmt.Errorf("providers.%s: %w", key, err)
		}
		if providerConfig.Name == "" {
			providerConfig.Name = key
			cfg.Providers[key] = providerConfig
		}
	}
	return &cfg, nil
}

// AddOrUpdateProvider updates a provider in a YAML file without discarding
// surrounding comments or provider-specific fields.
func AddOrUpdateProvider(path, key string, p provider.ProviderConfig) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.IsNotExist(err) {
		data = []byte("default_provider: \"\"\nproviders:\n")
	}
	updated, err := UpsertProviderBytes(data, key, p)
	if err != nil {
		return err
	}
	return os.WriteFile(path, updated, 0644)
}

// RemoveProvider removes a provider from a YAML file.
func RemoveProvider(path, key string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	updated, err := RemoveProviderBytes(data, key)
	if err != nil {
		return err
	}
	return os.WriteFile(path, updated, 0644)
}

// UpsertProviderBytes adds or updates a provider while retaining unknown
// provider attributes and comments attached to existing fields.
func UpsertProviderBytes(data []byte, key string, p provider.ProviderConfig) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	providers, err := ensureMapping(root, "providers")
	if err != nil {
		return nil, err
	}
	providerNode := mappingValue(providers, key)
	if providerNode == nil {
		providerNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		appendMapping(providers, scalarNode(key), providerNode)
	} else if providerNode.Kind == yaml.ScalarNode && providerNode.Tag == "!!null" {
		providerNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMapping(providers, key, providerNode)
	} else if providerNode.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("providers.%s must be a mapping", key)
	}
	providerNode.Style &^= yaml.FlowStyle
	setString(providerNode, "name", p.Name)
	setString(providerNode, "type", p.Type)
	setString(providerNode, "base_url", p.BaseURL)
	setString(providerNode, "api_key", p.APIKey)
	setString(providerNode, "model", p.Model)
	if len(p.Models) == 0 {
		removeMapping(providerNode, "models")
	} else {
		sequence := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, model := range p.Models {
			sequence.Content = append(sequence.Content, scalarNode(model))
		}
		setMapping(providerNode, "models", sequence)
	}
	if p.ModelSelfManagement {
		setMapping(providerNode, "model_self_management", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})
	} else {
		removeMapping(providerNode, "model_self_management")
	}
	if strings.TrimSpace(p.ReasoningRetention) != "" {
		setString(providerNode, "reasoning_retention", strings.TrimSpace(p.ReasoningRetention))
	}
	if len(p.ModelOptions) > 0 {
		modelOptionsNode, err := ensureMapping(providerNode, "model_options")
		if err != nil {
			return nil, err
		}
		modelKeys := make([]string, 0, len(p.ModelOptions))
		for modelID := range p.ModelOptions {
			modelKeys = append(modelKeys, modelID)
		}
		sort.Strings(modelKeys)
		for _, modelID := range modelKeys {
			opt := p.ModelOptions[modelID]
			optNode, err := ensureMapping(modelOptionsNode, modelID)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(opt.ReasoningRetention) != "" {
				setString(optNode, "reasoning_retention", strings.TrimSpace(opt.ReasoningRetention))
			}
		}
	}
	if scalarValue(mappingValue(root, "default_provider")) == "" {
		setString(root, "default_provider", key)
	}
	return encodeDocument(doc)
}

// RemoveProviderBytes removes a provider from an in-memory YAML document.
func RemoveProviderBytes(data []byte, key string) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	if providers := mappingValue(root, "providers"); providers != nil {
		if providers.Kind == yaml.ScalarNode && providers.Tag == "!!null" {
			return encodeDocument(doc)
		}
		if providers.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("providers must be a mapping")
		}
		wasFlow := providers.Style&yaml.FlowStyle != 0
		providers.Style &^= yaml.FlowStyle
		removeMapping(providers, key)
		if wasFlow {
			for index := 1; index < len(providers.Content); index += 2 {
				if child := providers.Content[index]; child != nil && child.Kind == yaml.MappingNode {
					child.Style &^= yaml.FlowStyle
				}
			}
		}
	}
	return encodeDocument(doc)
}

// UpdateHubModeBytes updates hub.mode in a YAML config document while
// preserving surrounding comments and formatting.
func UpdateHubModeBytes(data []byte, mode string) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	hubNode, err := ensureMapping(root, "hub")
	if err != nil {
		return nil, err
	}
	setString(hubNode, "mode", strings.TrimSpace(mode))
	return encodeValidatedDocument(doc)
}

// UpdateHubModeFile updates hub.mode in config.yaml, creating the file and
// parent directories if they do not exist yet.
func UpdateHubModeFile(path, mode string) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.IsNotExist(err) {
		data = []byte("default_provider: \"\"\nproviders:\n")
	}
	updated, err := UpdateHubModeBytes(data, mode)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, updated, 0644)
}

// UpsertHubRemoteBytes adds or updates hub.remotes.<name> in a YAML config
// document while preserving surrounding comments and formatting.
func UpsertHubRemoteBytes(data []byte, name string, remote HubRemoteConfig) ([]byte, error) {
	name = strings.TrimSpace(name)
	if err := ValidateRemotePresetName(name); err != nil {
		return nil, err
	}
	if strings.TrimSpace(remote.Host) == "" {
		return nil, fmt.Errorf("remote preset %q requires a host", name)
	}
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	hubNode, err := ensureMapping(root, "hub")
	if err != nil {
		return nil, err
	}
	remotesNode, err := ensureMapping(hubNode, "remotes")
	if err != nil {
		return nil, err
	}
	entry := mappingValue(remotesNode, name)
	if entry == nil {
		entry = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		appendMapping(remotesNode, scalarNode(name), entry)
	} else if entry.Kind == yaml.ScalarNode && entry.Tag == "!!null" {
		entry = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMapping(remotesNode, name, entry)
	} else if entry.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("hub.remotes.%s must be a mapping", name)
	}
	entry.Style &^= yaml.FlowStyle
	setString(entry, "host", strings.TrimSpace(remote.Host))
	removeMapping(entry, "dir")
	if user := strings.TrimSpace(remote.User); user != "" {
		setString(entry, "user", user)
	} else {
		removeMapping(entry, "user")
	}
	if remote.Port > 0 {
		setMapping(entry, "port", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(remote.Port)})
	} else {
		removeMapping(entry, "port")
	}
	if keyFile := strings.TrimSpace(remote.KeyFile); keyFile != "" {
		setString(entry, "key_file", keyFile)
	} else {
		removeMapping(entry, "key_file")
	}
	return encodeValidatedDocument(doc)
}

// UpsertHubRemoteFile adds or updates hub.remotes.<name> in config.yaml,
// creating the file and parent directories if they do not exist yet.
func UpsertHubRemoteFile(path, name string, remote HubRemoteConfig) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.IsNotExist(err) {
		data = []byte("default_provider: \"\"\nproviders: {}\n")
	}
	updated, err := UpsertHubRemoteBytes(data, name, remote)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, updated, 0600)
}

// UpdateTopLevelBytes sets or clears the top-level proxy and provider settings.
func UpdateTopLevelBytes(data []byte, defaultProvider, proxyURL, apiKey, listen string) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	setString(root, "default_provider", defaultProvider)
	setString(root, "proxy_url", proxyURL)
	setString(root, "api_key", apiKey)
	setString(root, "listen", listen)
	return encodeValidatedDocument(doc)
}

// UpdateDatabaseBytes sets or clears database backup options and validates the
// resulting policy before returning it.
func UpdateDatabaseBytes(data []byte, backupInterval string, backupKeep *int) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	database, err := ensureMapping(root, "database")
	if err != nil {
		return nil, err
	}
	setString(database, "backup_interval", backupInterval)
	if backupKeep == nil {
		removeMapping(database, "backup_keep")
	} else {
		setMapping(database, "backup_keep", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprint(*backupKeep)})
	}
	return encodeValidatedDocument(doc)
}

// UpdateSessionCompactionBytes sets or clears session retention and compaction
// defaults and validates the resulting session policy.
func UpdateSessionCompactionBytes(data []byte, retention string, auto *bool, threshold string, refreshTurns *int) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	session, err := ensureMapping(root, "session")
	if err != nil {
		return nil, err
	}
	setString(session, "retention", retention)
	compaction, err := ensureMapping(session, "compaction")
	if err != nil {
		return nil, err
	}
	if auto == nil {
		removeMapping(compaction, "auto")
	} else {
		value := "false"
		if *auto {
			value = "true"
		}
		setMapping(compaction, "auto", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value})
	}
	if threshold == "" {
		removeMapping(compaction, "threshold")
	} else {
		setMapping(compaction, "threshold", scalarNode(threshold))
	}
	if refreshTurns == nil {
		removeMapping(compaction, "refresh_turns")
	} else {
		setMapping(compaction, "refresh_turns", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprint(*refreshTurns)})
	}
	return encodeValidatedDocument(doc)
}

// AddSessionRuleBytes appends a validated Scheme A or Scheme B rule.
func AddSessionRuleBytes(data []byte, rule SessionRuleInput) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	session, err := ensureMapping(root, "session")
	if err != nil {
		return nil, err
	}
	rules := mappingValue(session, "rules")
	if rules == nil || rules.Kind == yaml.ScalarNode && rules.Tag == "!!null" {
		rules = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		setMapping(session, "rules", rules)
	} else if rules.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("session.rules must be a sequence")
	}
	rules.Style &^= yaml.FlowStyle
	ruleNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	match := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, entry := range rule.Match {
		if entry.Provider == "" && entry.ProviderType == "" {
			match.Content = append(match.Content, scalarNode(entry.ID))
			continue
		}
		mapping := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if entry.ID != "" {
			appendMapping(mapping, scalarNode("id"), scalarNode(entry.ID))
		}
		if entry.Provider != "" {
			appendMapping(mapping, scalarNode("provider"), scalarNode(entry.Provider))
		}
		if entry.ProviderType != "" {
			appendMapping(mapping, scalarNode("provider_type"), scalarNode(entry.ProviderType))
		}
		match.Content = append(match.Content, mapping)
	}
	appendMapping(ruleNode, scalarNode("match"), match)
	compaction := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if rule.Auto != nil {
		value := "false"
		if *rule.Auto {
			value = "true"
		}
		appendMapping(compaction, scalarNode("auto"), &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value})
	}
	if rule.Threshold != "" {
		appendMapping(compaction, scalarNode("threshold"), scalarNode(rule.Threshold))
	}
	appendMapping(ruleNode, scalarNode("compaction"), compaction)
	rules.Content = append(rules.Content, ruleNode)
	return encodeValidatedDocument(doc)
}

// RemoveSessionRuleBytes removes a zero-based session rule index.
func RemoveSessionRuleBytes(data []byte, index int) ([]byte, error) {
	doc, root, err := parseMappingDocument(data)
	if err != nil {
		return nil, err
	}
	session := mappingValue(root, "session")
	if session == nil || session.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("session.rules index %d out of range", index)
	}
	rules := mappingValue(session, "rules")
	if rules == nil || rules.Kind != yaml.SequenceNode || index < 0 || index >= len(rules.Content) {
		return nil, fmt.Errorf("session.rules index %d out of range", index)
	}
	rules.Content = append(rules.Content[:index], rules.Content[index+1:]...)
	return encodeValidatedDocument(doc)
}

func encodeValidatedDocument(doc *yaml.Node) ([]byte, error) {
	data, err := encodeDocument(doc)
	if err != nil {
		return nil, err
	}
	if _, err := ParseBytes(data); err != nil {
		return nil, err
	}
	return data, nil
}

func parseMappingDocument(data []byte) (*yaml.Node, *yaml.Node, error) {
	doc := &yaml.Node{Kind: yaml.DocumentNode}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := yaml.Unmarshal(data, doc); err != nil {
			return nil, nil, fmt.Errorf("parse config YAML: %w", err)
		}
	}
	if len(doc.Content) == 0 {
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("root of config is not a mapping node")
	}
	root.Style &^= yaml.FlowStyle
	return doc, root, nil
}

func encodeDocument(doc *yaml.Node) ([]byte, error) {
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode config YAML: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("finish config YAML: %w", err)
	}
	return output.Bytes(), nil
}

func scalarNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index+1]
		}
	}
	return nil
}

func appendMapping(mapping, key, value *yaml.Node) {
	mapping.Content = append(mapping.Content, key, value)
}

func ensureMapping(parent *yaml.Node, key string) (*yaml.Node, error) {
	value := mappingValue(parent, key)
	if value == nil {
		value = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		appendMapping(parent, scalarNode(key), value)
		return value, nil
	}
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		replacement := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMapping(parent, key, replacement)
		return replacement, nil
	}
	if value.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must be a mapping", key)
	}
	value.Style &^= yaml.FlowStyle
	return value, nil
}

func setString(mapping *yaml.Node, key, value string) {
	if value == "" {
		removeMapping(mapping, key)
		return
	}
	setMapping(mapping, key, scalarNode(value))
}

func setMapping(mapping *yaml.Node, key string, value *yaml.Node) {
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			previous := mapping.Content[index+1]
			value.HeadComment = previous.HeadComment
			value.LineComment = previous.LineComment
			value.FootComment = previous.FootComment
			mapping.Content[index+1] = value
			return
		}
	}
	appendMapping(mapping, scalarNode(key), value)
}

func removeMapping(mapping *yaml.Node, key string) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			mapping.Content = append(mapping.Content[:index], mapping.Content[index+2:]...)
			return
		}
	}
}

func scalarValue(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	return node.Value
}
