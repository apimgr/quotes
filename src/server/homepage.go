package server

import (
	"net/http"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/paths"
)

func homepageAPIHandler(w http.ResponseWriter, r *http.Request) {
	lang := languageFor(r)
	writeSuccess(w, homepageRouteResponse{
		Title:       i18n.Format(lang, "homepage.title", map[string]string{"project_name": paths.ProjectName}),
		Description: i18n.Translate(lang, "homepage.description"),
		Actions:     []homepageActionRouteData{},
		Stats:       []homepageStatRouteData{},
		Sections:    []map[string]interface{}{},
	})
}
