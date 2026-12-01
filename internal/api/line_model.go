package api

import (
	"strings"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/pattern"
	"github.com/yhw5231/fluxgate/internal/router"
)

// lineModelApplies matches the actual upstream model stored in a circuit to the
// models this line can serve. A shared credential alone is not a model match.
func lineModelApplies(route domain.Route, channel domain.Channel, model string) bool {
	actual := router.ActualModel(routedModelName(route), route, channel)
	if route.IsGroup() || pattern.IsExact(route.ModelPattern) {
		return model == actual
	}
	if strings.TrimSpace(route.DisplayName) != "" && model == actual {
		return true
	}
	source := strings.TrimSpace(channel.SourceModel)
	admits := func(requested string) bool {
		return pattern.MatchName(requested, route.ModelPattern) &&
			(source == "" || pattern.MatchName(requested, source)) &&
			router.ActualModel(requested, route, channel) == model
	}
	if admits(model) || (pattern.IsExact(source) && admits(source)) {
		return true
	}
	for _, mapping := range route.ModelMapping {
		if strings.TrimSpace(mapping.Target) != model {
			continue
		}
		if pattern.IsExact(mapping.Pattern) {
			if admits(mapping.Pattern) {
				return true
			}
		} else if !pattern.IsExact(source) {
			// A pattern mapping retains its concrete output in the circuit,
			// but not the original request name that matched its input.
			return true
		}
	}
	return false
}
