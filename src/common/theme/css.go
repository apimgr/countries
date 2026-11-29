package theme

import (
	"fmt"
	"strings"
)

// CSSVariables returns the canonical theme variables consumed by project stylesheets.
func CSSVariables() string {
	var css strings.Builder
	css.WriteString("@layer tokens {\n")
	writeCSSPalette(&css, "html.theme-dark, html.theme-light, html.theme-auto, .theme-preview.theme-dark, .theme-preview.theme-light", ThemePaletteDark, false)
	writeCSSPalette(&css, "html.theme-light, .theme-preview.theme-light", ThemePaletteLight, true)
	css.WriteString("@media (prefers-color-scheme: light) {\n")
	writeCSSPalette(&css, "html.theme-auto", ThemePaletteLight, true)
	css.WriteString("}\n}\n")
	return css.String()
}

func writeCSSPalette(css *strings.Builder, selector string, palette ThemePalette, light bool) {
	secondarySurface, cardSurface, hoverSurface := "#21222c", "#2b2d3a", "#343746"
	colorScheme := "dark"
	activeSurface, codeSurface, borderHover, borderStrong := "#44475a", "rgba(255, 255, 255, 0.1)", "#6272a4", "#7f8bb8"
	successBackground, errorBackground := "rgba(80, 250, 123, 0.15)", "rgba(255, 85, 85, 0.15)"
	warningBackground, infoBackground := "rgba(255, 184, 108, 0.15)", "rgba(139, 233, 253, 0.15)"
	errorText, onError := "#ffb3ba", "#111111"
	primaryBackground, onPrimary, overlay := "rgba(189, 147, 249, 0.15)", "#000000", "rgba(0, 0, 0, 0.6)"
	if light {
		colorScheme = "light"
		secondarySurface, cardSurface, hoverSurface = "#f6f8fa", "#ffffff", "#eff2f5"
		activeSurface, codeSurface, borderHover, borderStrong = "#e6eaef", "rgba(0, 0, 0, 0.05)", "#818b98", "#818b98"
		successBackground, errorBackground = "rgba(26, 127, 55, 0.05)", "rgba(209, 36, 47, 0.05)"
		warningBackground, infoBackground = "rgba(154, 103, 0, 0.05)", "rgba(9, 105, 218, 0.05)"
		errorText, onError = "#b4232d", "#ffffff"
		primaryBackground, onPrimary, overlay = "rgba(9, 105, 218, 0.12)", "#ffffff", "rgba(0, 0, 0, 0.4)"
	}
	fmt.Fprintf(css, `%s {
  color-scheme: %s;
  --color-bg: %s;
  --color-bg-secondary: %s;
  --color-bg-card: %s;
  --color-bg-hover: %s;
  --color-bg-active: %s;
  --color-code-bg: %s;
  --color-text: %s;
  --color-muted: %s;
  --color-border-strong: %s;
  --color-primary: %s;
  --color-primary-bg: %s;
  --color-secondary: %s;
  --color-accent: %s;
  --color-on-primary: %s;
  --color-on-error: %s;
  --color-error-text: %s;
  --color-overlay: %s;
  --color-success: %s;
  --color-success-bg: %s;
  --color-warning: %s;
  --color-warning-bg: %s;
  --color-error: %s;
  --color-error-bg: %s;
  --color-info: %s;
  --color-info-bg: %s;
  --color-border: %s;
  --color-border-hover: %s;
}
	`, selector, colorScheme, palette.Background, secondarySurface, cardSurface, hoverSurface,
		activeSurface, codeSurface, palette.Foreground, palette.Muted, borderStrong, palette.Primary, primaryBackground,
		palette.Secondary, palette.Accent, onPrimary, onError, errorText, overlay, palette.Success, successBackground, palette.Warning,
		warningBackground, palette.Error, errorBackground, palette.Info, infoBackground, palette.Border, borderHover)
}
