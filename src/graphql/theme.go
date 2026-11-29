package graphql

import (
	"fmt"
	"strconv"
	"strings"

	commontheme "github.com/apimgr/countries/src/common/theme"
)

// CSSVariables returns GraphiQL's HSL variables derived from the shared palette.
func CSSVariables() string {
	var css strings.Builder
	writeGraphiQLPalette(&css, ".graphiql-container, .CodeMirror-info, .CodeMirror-lint-tooltip, reach-portal", commontheme.ThemePaletteDark)
	writeGraphiQLPalette(&css, "body.graphiql-dark .graphiql-container, body.graphiql-dark .CodeMirror-info, body.graphiql-dark .CodeMirror-lint-tooltip, body.graphiql-dark reach-portal", commontheme.ThemePaletteDark)
	writeGraphiQLPalette(&css, "body.graphiql-light .graphiql-container, body.graphiql-light .CodeMirror-info, body.graphiql-light .CodeMirror-lint-tooltip, body.graphiql-light reach-portal", commontheme.ThemePaletteLight)
	css.WriteString("@media (prefers-color-scheme: light) {\n")
	writeGraphiQLPalette(&css, "html.theme-auto .graphiql-container, html.theme-auto .CodeMirror-info, html.theme-auto .CodeMirror-lint-tooltip, html.theme-auto reach-portal", commontheme.ThemePaletteLight)
	css.WriteString("}\n")
	css.WriteString(graphiQLThemeCSS)
	return css.String()
}

const graphiQLThemeCSS = `#graphiql {
  box-sizing: border-box;
  width: 100%;
  max-width: 100%;
  min-width: 0;
  min-height: 32rem;
  overflow: hidden;
  contain: layout paint;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-lg);
}

.graphiql-container {
  box-sizing: border-box;
  width: 100%;
  max-width: 100%;
  min-width: 0;
  height: 32rem;
  min-height: 32rem;
}

.graphiql-plugin:empty,
.graphiql-editor-tool[aria-hidden="true"] {
  display: none;
}

.graphiql-container,
.graphiql-container .graphiql-sidebar,
.graphiql-container .graphiql-main,
.graphiql-container .graphiql-sessions,
.graphiql-container .graphiql-session,
.graphiql-container .graphiql-session > div,
.graphiql-container .graphiql-editors,
.graphiql-container .graphiql-query-editor,
.graphiql-container .graphiql-query-editor-wrapper,
.graphiql-container .graphiql-response,
.graphiql-container .graphiql-footer {
  box-sizing: border-box;
  min-width: 0;
  max-width: 100%;
  background-color: var(--color-bg);
  color: var(--color-text);
}

.graphiql-container .CodeMirror {
  box-sizing: border-box;
  min-width: 0;
  max-width: 100%;
  background: var(--color-code-bg);
  color: var(--color-text);
}

.graphiql-container .CodeMirror-gutters {
  background: var(--color-bg-secondary);
  border-color: var(--color-border);
}

.graphiql-container .graphiql-execute-button {
  min-width: var(--tap-target);
  min-height: var(--tap-target);
  background: var(--color-primary);
  color: var(--color-on-primary);
}

.graphiql-container button,
.graphiql-container a,
.graphiql-container [role="button"] {
  min-width: 24px;
  min-height: 24px;
}

.graphiql-container a {
  display: inline-flex;
  align-items: center;
}

#graphiql:not(:empty) ~ #graphql-form {
  display: none;
}

@media (max-width: 767px) {
  #graphiql,
  .graphiql-container {
    height: 40rem;
    min-height: 40rem;
  }

  .graphiql-container .graphiql-sidebar {
    flex: 0 0 44px;
    width: 44px;
    padding: 4px;
  }

  .graphiql-container .graphiql-toolbar {
    width: 44px;
    margin-inline-start: 4px;
  }

  .graphiql-container .graphiql-editor-tools {
    display: none;
  }

  .graphiql-container .graphiql-tab-add {
    display: none;
  }

  .graphiql-container .graphiql-logo {
    display: none;
  }

  .graphiql-container button,
  .graphiql-container a,
  .graphiql-container [role="button"] {
    min-width: 44px;
    min-height: 44px;
  }
}
`

func writeGraphiQLPalette(css *strings.Builder, selector string, palette commontheme.ThemePalette) {
	colors := []string{
		hexToHSL(palette.Primary), hexToHSL(palette.Secondary), hexToHSL(palette.Accent), hexToHSL(palette.Info),
		hexToHSL(palette.Success), hexToHSL(palette.Warning), hexToHSL(palette.Error),
		hexToHSL(palette.Foreground), hexToHSL(palette.Background),
	}
	fmt.Fprintf(css, `%s {
  --color-primary: %s;
  --color-secondary: %s;
  --color-tertiary: %s;
  --color-info: %s;
  --color-success: %s;
  --color-warning: %s;
  --color-error: %s;
  --color-neutral: %s;
  --color-base: %s;
}
`, selector, colors[0], colors[1], colors[2], colors[3], colors[4], colors[5], colors[6], colors[7], colors[8])
}

func hexToHSL(value string) string {
	value = strings.TrimPrefix(value, "#")
	if len(value) != 6 {
		return "0, 0%, 0%"
	}
	raw, err := strconv.ParseUint(value, 16, 24)
	if err != nil {
		return "0, 0%, 0%"
	}
	r, g, b := float64(raw>>16)/255, float64((raw>>8)&0xff)/255, float64(raw&0xff)/255
	max := max(r, g, b)
	min := min(r, g, b)
	delta := max - min
	hue := 0.0
	if delta != 0 {
		switch max {
		case r:
			hue = 60 * ((g - b) / delta)
			if g < b {
				hue += 360
			}
		case g:
			hue = 60 * (((b - r) / delta) + 2)
		case b:
			hue = 60 * (((r - g) / delta) + 4)
		}
	}
	lightness := (max + min) / 2
	saturation := 0.0
	if delta != 0 {
		saturation = delta / (1 - abs(2*lightness-1))
	}
	return fmt.Sprintf("%.1f, %.1f%%, %.1f%%", hue, saturation*100, lightness*100)
}

func abs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}
