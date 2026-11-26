package provider

import (
	"net/http"
	"time"
)

var Index ProviderTypeIndex

func init() {
	Index = NewProviderTypeIndex()
	c := &http.Client{Timeout: 10 * time.Second}
	Index.Register(&commonProviderType{
		c:               c,
		id:              "ollama",
		pinger:          OllamaPing,
		modelIdsGetter:  OllamaGetModelIds,
		modelInfoGetter: OllamaGetModelInfo,
		modelLoader:     OllamaLoadModel,
		modelUnloader:   OllamaUnloadModel,
	})
	Index.Register(&commonProviderType{
		c:               c,
		id:              "lmstudio",
		pinger:          LmStudioPing,
		modelIdsGetter:  LmStudioGetModelIds,
		modelInfoGetter: LmStudioGetModelInfo,
		modelLoader:     LmStudioLoadModel,
		modelUnloader:   LmStudioUnloadModel,
	})
	Index.Register(&commonProviderType{
		c:               c,
		id:              "llama-server",
		pinger:          LlamaServerPing,
		modelIdsGetter:  LlamaServerGetModelIds,
		modelInfoGetter: LlamaServerGetModelInfo,
		modelLoader:     LlamaServerLoadModel,
		modelUnloader:   LlamaServerUnloadModel,
	})
	Index.Register(&commonProviderType{
		c:               c,
		id:              "strata",
		pinger:          StrataPing,
		modelIdsGetter:  StrataGetModelIds,
		modelInfoGetter: StrataGetModelInfo,
		modelLoader:     StrataLoadModel,
		modelUnloader:   StrataUnloadModel,
	})
	Index.Register(&commonProviderType{
		c:               c,
		id:              "openai",
		pinger:          OpenAIPing,
		modelIdsGetter:  OpenAIGetModelIds,
		modelInfoGetter: OpenAIGetModelInfo,
	})
	Index.Register(&copilotProviderType{
		c:        c,
		sessions: make(map[string]*copilotSession),
	})
}

// ProviderTypeIndex is an interface for managing a registry of provider types.
type ProviderTypeIndex interface {
	// Register registers a new provider type with the given name.
	Register(providerType ProviderType)

	// Get retrieves a registered provider type by the type string.
	Get(id string) (ProviderType, bool)
}

// defaultProviderTypeIndex is a default implementation of the ProviderTypeIndex interface.
type defaultProviderTypeIndex struct {
	providerTypes map[string]ProviderType
}

// NewProviderTypeIndex creates a new instance of defaultProviderTypeIndex.
func NewProviderTypeIndex() *defaultProviderTypeIndex {
	return &defaultProviderTypeIndex{
		providerTypes: make(map[string]ProviderType),
	}
}

// Register registers a new provider type with the given name.
func (index *defaultProviderTypeIndex) Register(providerType ProviderType) {
	index.providerTypes[providerType.GetId()] = providerType
}

// Get retrieves a registered provider type by the type string.
func (index *defaultProviderTypeIndex) Get(id string) (ProviderType, bool) {
	providerType, exists := index.providerTypes[id]
	return providerType, exists
}
