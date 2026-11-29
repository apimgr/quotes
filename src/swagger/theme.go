package swagger

// CSS returns Swagger UI overrides that consume the shared project palette.
func CSS() string {
	return `@import url("/static/vendor/swagger-ui/swagger-ui.css") layer(reset);
@layer pages {
[id="swagger-ui"]{inline-size:100%;min-inline-size:0;min-block-size:60dvh;max-inline-size:100%;overflow-x:auto;color:var(--theme-foreground);background:var(--theme-background)}
.swagger-ui{min-inline-size:0;max-inline-size:100%;color:var(--theme-foreground)}
.swagger-ui .topbar,.swagger-ui .scheme-container,.swagger-ui .opblock,.swagger-ui .info,.swagger-ui .model-box,.swagger-ui section.models{background:var(--theme-surface);color:var(--theme-foreground);border-color:var(--theme-border)}
.swagger-ui .topbar{display:none}
.swagger-ui .opblock-tag,.swagger-ui .opblock .opblock-summary-description,.swagger-ui .opblock .opblock-summary-path,.swagger-ui .opblock .opblock-summary-method,.swagger-ui .markdown p,.swagger-ui .markdown li,.swagger-ui .parameter__name,.swagger-ui .parameter__type,.swagger-ui table thead tr td,.swagger-ui table thead tr th{color:var(--theme-foreground)}
.swagger-ui .opblock .opblock-section-header{background:var(--theme-surface-alt);color:var(--theme-foreground)}
.swagger-ui a,.swagger-ui .info a{color:var(--theme-primary)}
.swagger-ui button,.swagger-ui .btn{border-color:var(--theme-border);color:var(--theme-foreground);box-shadow:none}
.swagger-ui .btn.execute{background:var(--theme-primary);border-color:var(--theme-primary);color:var(--theme-background)}
.swagger-ui .btn-danger{background:var(--theme-error);border-color:var(--theme-error);color:var(--color-on-error)}
.swagger-ui input,.swagger-ui select,.swagger-ui textarea{background:var(--theme-background);border-color:var(--theme-border);color:var(--theme-foreground)}
.swagger-ui button,.swagger-ui .btn,.swagger-ui input,.swagger-ui select,.swagger-ui textarea{min-block-size:44px;min-inline-size:44px}
.swagger-ui a[href]{display:inline-flex;min-block-size:44px;min-inline-size:44px;align-items:center}
.swagger-ui pre,.swagger-ui .version-stamp>pre{background:var(--theme-surface-alt);color:var(--theme-foreground)}
.swagger-ui .renderedMarkdown,.swagger-ui .renderedMarkdown p,.swagger-ui .renderedMarkdown li{color:var(--theme-foreground)}
.swagger-ui .opblock .opblock-summary-method{background:var(--theme-surface-alt);color:var(--theme-foreground);text-shadow:none}
.swagger-ui .view-line-link.copy-to-clipboard{display:inline-flex;inline-size:44px;min-inline-size:44px;flex:0 0 44px;align-items:center;justify-content:center}
.swagger-ui .view-line-link.copy-to-clipboard>button{inline-size:44px;min-inline-size:44px}
.swagger-ui .json-schema-2020-12-accordion{background:var(--theme-surface);color:var(--theme-foreground)}
.swagger-ui .json-schema-2020-12-head{background:var(--theme-background)}
.swagger-ui .json-schema-2020-12__title,.swagger-ui .json-schema-2020-12-accordion__children{color:var(--theme-foreground)}
.swagger-ui .json-schema-2020-12__attribute--primary{color:var(--theme-primary)}
.swagger-ui .response-col_status,.swagger-ui .response-col_links{color:var(--theme-foreground)}
.swagger-ui .response .response-col_description__inner div.markdown{color:var(--theme-foreground)}
}`
}
