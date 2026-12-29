package agent

import (
	"strings"

	"github.com/yookoala/golemmus/pkg/modelcatalog"
)

func modelDisplayName(info ModelInfo) string {
	if name := strings.TrimSpace(info.DisplayName); name != "" {
		return name
	}
	return info.ID
}

// modelOptionLabel composes the primary label for a model selector option:
// display name (falling back to raw ID), plus " [<quant>]" when a quant tag is present.
func modelOptionLabel(info ModelInfo) string {
	label := modelDisplayName(info)
	if quant := strings.TrimSpace(info.Tags["quant"]); quant != "" {
		label += " [" + quant + "]"
	}
	return label
}

// modelOptionDescription composes the secondary description for a model
// selector option: provider display name and canonical tag summary joined by
// " · ", omitting empty parts so no dangling separators appear.
func modelOptionDescription(info ModelInfo) string {
	providerName := strings.TrimSpace(modelProviderDisplayName(info))
	tagSummary := modelcatalog.FormatTagSummary(info.Tags)
	switch {
	case providerName != "" && tagSummary != "":
		return providerName + " · " + tagSummary
	case providerName != "":
		return providerName
	default:
		return tagSummary
	}
}
