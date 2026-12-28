package swagger

// CSSVariables returns Swagger role aliases that follow the shared palette.
func CSSVariables() string {
	return swaggerPaletteCSS + swaggerThemeCSS
}

const swaggerPaletteCSS = `html.theme-dark,
html.theme-light,
html.theme-auto {
  --swagger-bg: var(--color-bg);
  --swagger-bg-alt: var(--color-bg-secondary);
  --swagger-bg-elevated: var(--color-bg-card);
  --swagger-text: var(--color-text);
  --swagger-muted: var(--color-text);
  --swagger-border: var(--color-border);
  --swagger-link: var(--color-info);
  --swagger-get: var(--color-info);
  --swagger-post: var(--color-success);
  --swagger-put: var(--color-warning);
  --swagger-delete: var(--color-error);
  --swagger-purple: var(--color-primary);
}
`

const swaggerThemeCSS = `.swagger-ui {
  min-height: 12rem;
  padding: var(--space-4);
  border: 1px solid var(--swagger-border);
  border-radius: var(--radius-lg);
  background: var(--swagger-bg);
  color: var(--swagger-text);
}

.swagger-ui a,
.swagger-ui button,
.swagger-ui input,
.swagger-ui select,
.swagger-ui textarea,
.swagger-ui [role="button"] {
  min-inline-size: 24px;
  min-block-size: 24px;
}

.swagger-ui a {
  display: inline-flex;
  align-items: center;
  color: var(--swagger-text);
  text-decoration: underline;
}

.swagger-ui .info .title,
.swagger-ui .info h1,
.swagger-ui .info h2,
.swagger-ui .info h3,
.swagger-ui .info h4,
.swagger-ui .info h5,
.swagger-ui .opblock-tag,
.swagger-ui .opblock-summary-description,
.swagger-ui .opblock-description-wrapper p,
.swagger-ui .opblock-external-docs-wrapper p,
.swagger-ui .parameter__name,
.swagger-ui .parameter__type,
.swagger-ui .response-col_status,
.swagger-ui .responses-inner h4,
.swagger-ui .responses-inner h5,
.swagger-ui .model-title,
.swagger-ui .model,
.swagger-ui .prop-type,
.swagger-ui .servers-title,
.swagger-ui label,
.swagger-ui table thead tr th,
.swagger-ui .markdown p,
.swagger-ui .renderedMarkdown p {
  color: var(--swagger-text);
}

.swagger-ui .info li,
.swagger-ui .info p,
.swagger-ui .info table,
.swagger-ui .parameter__in,
.swagger-ui .parameter__extension,
.swagger-ui .response-col_description,
.swagger-ui .response-col_links,
.swagger-ui .model .property,
.swagger-ui .model .description,
.swagger-ui .markdown,
.swagger-ui .renderedMarkdown {
  color: var(--swagger-muted);
}

.swagger-ui a,
.swagger-ui .info a,
.swagger-ui .model .prop-type {
  color: var(--swagger-link);
}

.swagger-ui a:focus-visible,
.swagger-ui button:focus-visible,
.swagger-ui input:focus-visible,
.swagger-ui select:focus-visible,
.swagger-ui textarea:focus-visible {
  outline: 3px solid var(--swagger-purple);
  outline-offset: 2px;
}

.swagger-ui .scheme-container,
.swagger-ui .opblock .opblock-section-header,
.swagger-ui section.models,
.swagger-ui section.models h4,
.swagger-ui .model-container {
  border-color: var(--swagger-border);
  background: var(--swagger-bg-alt);
  color: var(--swagger-text);
}

.swagger-ui .opblock.opblock-get {
  border-color: var(--swagger-get);
  background: color-mix(in srgb, var(--swagger-get) 10%, var(--swagger-bg));
}

.swagger-ui .opblock.opblock-post {
  border-color: var(--swagger-post);
  background: color-mix(in srgb, var(--swagger-post) 10%, var(--swagger-bg));
}

.swagger-ui .opblock.opblock-put {
  border-color: var(--swagger-put);
  background: color-mix(in srgb, var(--swagger-put) 10%, var(--swagger-bg));
}

.swagger-ui .opblock.opblock-delete {
  border-color: var(--swagger-delete);
  background: color-mix(in srgb, var(--swagger-delete) 10%, var(--swagger-bg));
}

.swagger-ui .opblock .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock-summary-description,
.swagger-ui .opblock-description-wrapper,
.swagger-ui .parameter__name,
.swagger-ui .parameter__type,
.swagger-ui .response-col_status,
.swagger-ui .response-col_description,
.swagger-ui .model-title,
.swagger-ui .model,
.swagger-ui .model .property,
.swagger-ui .model .description,
.swagger-ui .markdown,
.swagger-ui .renderedMarkdown {
  color: var(--swagger-text);
}

.swagger-ui input,
.swagger-ui textarea,
.swagger-ui select {
  border: 1px solid var(--swagger-border);
  background: var(--swagger-bg-elevated);
  color: var(--swagger-text);
}

.swagger-ui textarea.curl {
  border: 1px solid var(--swagger-border);
  background: var(--swagger-bg-alt);
  color: var(--swagger-text);
}

.swagger-ui .btn {
  border: 1px solid var(--swagger-border);
  background: var(--swagger-bg-elevated);
  color: var(--swagger-text);
}

.swagger-ui .btn:hover {
  filter: brightness(1.12);
}

.swagger-ui .opblock .opblock-summary {
  display: flex;
  align-items: center;
}

.swagger-ui .opblock .opblock-summary-control {
  inline-size: auto;
  block-size: auto;
  min-inline-size: 0;
  min-block-size: 44px;
  flex: 1 1 0;
}

.swagger-ui .opblock .authorization__btn,
.swagger-ui .opblock .opblock-control-arrow {
  min-inline-size: 44px;
  min-block-size: 44px;
  flex: 0 0 44px;
  color: var(--swagger-text);
}

.swagger-ui .opblock .authorization__btn,
.swagger-ui .opblock .opblock-summary button:not(.opblock-summary-control):not(.opblock-control-arrow) {
  display: none;
}

.swagger-ui section.models .models-control {
  min-inline-size: 44px;
  min-block-size: 44px;
  color: var(--swagger-text);
}

.swagger-ui .opblock.opblock-get .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock.opblock-post .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock.opblock-put .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock.opblock-delete .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock.opblock-patch .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock.opblock-deprecated .opblock-summary-method {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .opblock.opblock-deprecated {
  opacity: 1;
  border-style: dashed;
  border-color: var(--swagger-muted);
  background: color-mix(in srgb, var(--swagger-muted) 8%, var(--swagger-bg));
}

.swagger-ui .opblock.opblock-deprecated a {
  color: var(--swagger-text);
}

.swagger-ui .opblock .opblock-summary-path,
.swagger-ui .opblock .opblock-summary-path__deprecated,
.swagger-ui .opblock .opblock-summary-description,
.swagger-ui .opblock .opblock-summary-operation-id,
.swagger-ui .opblock-tag a,
.swagger-ui .opblock-tag a span,
.swagger-ui .json-schema-2020-12,
.swagger-ui .json-schema-2020-12 button,
.swagger-ui .json-schema-2020-12__title,
.swagger-ui .json-schema-2020-12__attribute,
.swagger-ui .json-schema-2020-12-expand-deep-button {
  color: var(--swagger-text);
}

.swagger-ui .json-schema-2020-12,
.swagger-ui .json-schema-2020-12 button,
.swagger-ui .info .title small.version-stamp,
.swagger-ui .authorize button.btn.authorize {
  background: var(--swagger-bg-elevated);
}

.swagger-ui .json-schema-2020-12 a,
.swagger-ui .opblock-summary a,
.swagger-ui .authorize .btn span {
  color: var(--swagger-link);
}

.swagger-ui .opblock .opblock-summary .opblock-summary-path .nostyle,
.swagger-ui .opblock .opblock-summary .opblock-summary-path .nostyle * {
  color: var(--swagger-text);
}

.swagger-ui .info .title small pre,
.swagger-ui .authorize span {
  color: var(--swagger-text);
}

.swagger-ui .opblock.opblock-get .opblock-summary .opblock-summary-method,
.swagger-ui .opblock.opblock-post .opblock-summary .opblock-summary-method,
.swagger-ui .opblock.opblock-put .opblock-summary .opblock-summary-method,
.swagger-ui .opblock.opblock-delete .opblock-summary .opblock-summary-method {
  text-shadow: none;
}

.swagger-ui .info .title small.version-stamp {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .info .title small {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .authorize {
  color: var(--swagger-text);
}

.swagger-ui .authorize button,
.swagger-ui .authorize .btn {
  color: var(--swagger-text);
  background: var(--swagger-bg-elevated);
}

.swagger-ui .authorize button span,
.swagger-ui .authorize .btn span {
  color: var(--swagger-text);
}

.swagger-ui .json-schema-2020-12 button:focus-visible,
.swagger-ui .authorize .btn:focus-visible,
.swagger-ui .models-control:focus-visible,
.swagger-ui .opblock-control-arrow:focus-visible {
  outline: 3px solid var(--swagger-purple);
  outline-offset: 2px;
}

.swagger-ui {
  padding: var(--space-2);
}

#swagger-ui {
  min-block-size: 100vh;
}

.swagger-ui pre,
.swagger-ui .highlight-code,
.swagger-ui .microlight {
  background: var(--swagger-bg-alt);
  color: var(--swagger-text);
}

@media (min-width: 768px) {
  .swagger-ui {
    padding: var(--space-4);
  }
}

@media (max-width: 767px) {
  .swagger-ui a,
  .swagger-ui button,
  .swagger-ui input,
  .swagger-ui select,
  .swagger-ui textarea,
  .swagger-ui [role="button"] {
    min-inline-size: 44px;
    min-block-size: 44px;
  }

  .swagger-ui section.models .models-control {
    min-inline-size: 44px;
    min-block-size: 44px;
  }

  .swagger-ui .opblock .opblock-summary {
    flex-wrap: wrap;
  }

  .swagger-ui .opblock .opblock-summary-control {
    flex: 1 0 100%;
  }

  .swagger-ui .opblock .opblock-control-arrow {
    flex: 0 0 44px;
  }

}
`
