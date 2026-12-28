//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	cdpage "github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

type layoutViewport struct {
	width  int64
	height int64
}

var layoutViewports = []layoutViewport{
	{320, 640}, {375, 812}, {390, 844}, {639, 800}, {640, 800},
	{767, 900}, {768, 1024}, {820, 1180}, {1023, 900}, {1024, 768},
	{1279, 900}, {1280, 800}, {1440, 900}, {1920, 1080},
}

func TestComponentModalFallbackWithoutJavaScript(t *testing.T) {
	ctx := browserContext(t)
	if err := chromedp.Do(ctx,
		disableScripts(),
		setViewport(1280, 800),
		setBrowserAuthorization(e2eOperatorToken),
		chromedp.Navigate(baseURL+"/debug/components"),
		chromedp.WaitVisible("[data-modal-open]"),
		chromedp.Click("[data-modal-open]"),
		chromedp.WaitVisible("dialog.modal:target"),
	); err != nil {
		t.Fatalf("open component modal fallback without JavaScript: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Click("dialog.modal:target .modal-actions noscript a"), chromedp.WaitNotPresent("dialog.modal:target")); err != nil {
		t.Fatalf("close component modal fallback without JavaScript: %v", err)
	}
}

func setBrowserAuthorization(token string) chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		headers := network.Headers{}
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
		_, err := cdp.Call(ctx, target, network.SetExtraHTTPHeaders, network.SetExtraHTTPHeadersParams{Headers: headers})
		return chromedp.Void{}, err
	}
}

func emulateLayoutColorScheme(scheme string) chromedp.Action[chromedp.Void] {
	return protocolAction(emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{
		Features: []*emulation.MediaFeature{
			{Name: "prefers-color-scheme", Value: scheme},
			{Name: "prefers-reduced-motion", Value: "reduce"},
		},
	})
}

func TestTier4LayoutAccessibilityMatrix(t *testing.T) {
	axe, err := os.ReadFile(filepath.Join("vendor", "axe.min.js"))
	if err != nil {
		t.Fatalf("read vendored axe-core: %v", err)
	}
	ctx, cancel := context.WithTimeout(browserRoot, 90*time.Minute)
	ctx, closeBrowser := chromedp.NewContext(ctx, chromedp.WithNewBrowserContext())
	t.Cleanup(func() {
		closeBrowser()
		cancel()
	})
	var consoleMu sync.Mutex
	var consoleIssues []string
	if err := chromedp.Do(ctx, protocolAction(runtime.Enable, cdp.Empty{})); err != nil {
		t.Fatal(err)
	}
	listenTargetEvent(ctx, runtime.ConsoleAPICalled, func(entry runtime.EventConsoleAPICalled) {
		if entry.Type != runtime.ConsoleAPICalledTypeError && entry.Type != runtime.ConsoleAPICalledTypeWarning {
			return
		}
		var message strings.Builder
		for _, argument := range entry.Args {
			if message.Len() > 0 {
				message.WriteByte(' ')
			}
			if argument.Value != nil {
				fmt.Fprint(&message, argument.Value)
			} else {
				message.WriteString(argument.Description)
			}
		}
		consoleMu.Lock()
		consoleIssues = append(consoleIssues, fmt.Sprintf("%s: %s", entry.Type, message.String()))
		consoleMu.Unlock()
	})
	listenTargetEvent(ctx, runtime.ExceptionThrown, func(entry runtime.EventExceptionThrown) {
		if entry.ExceptionDetails != nil {
			consoleMu.Lock()
			consoleIssues = append(consoleIssues, "exception: "+entry.ExceptionDetails.Text)
			consoleMu.Unlock()
		}
	})
	setup := func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		_, err := cdp.Call(ctx, target, cdpage.AddScriptToEvaluateOnNewDocument,
			cdpage.AddScriptToEvaluateOnNewDocumentParams{Source: string(axe) + `
window.__countriesCLS = 0;
window.__countriesLayoutShifts = [];
new PerformanceObserver(list => {
  for (const entry of list.getEntries()) if (!entry.hadRecentInput) {
    window.__countriesCLS += entry.value;
    window.__countriesLayoutShifts.push(JSON.stringify({value: entry.value, sources: entry.sources.map(source => ({node: source.node?.tagName + (source.node?.id ? '#' + source.node.id : '') + (typeof source.node?.className === 'string' && source.node.className ? '.' + source.node.className.trim().replace(/\\s+/g, '.') : ''), previous: source.previousRect, current: source.currentRect}))}));
  }
}).observe({type: 'layout-shift', buffered: true});`})
		return chromedp.Void{}, err
	}
	if err := chromedp.Do(ctx, setup); err != nil {
		t.Fatal(err)
	}

	layoutPages := append(append([]pageCase(nil), pages...),
		pageCase{path: "/debug/components", title: "Component gallery", content: "Shared component states"},
		pageCase{path: "/not-a-real-page", title: "Request error", content: "The requested page was not found."},
		pageCase{path: "/debug/error500", title: "Request error", content: "The request could not be completed"},
	)
	for _, page := range layoutPages {
		for _, viewport := range layoutViewports {
			viewport := viewport
			t.Run(fmt.Sprintf("%s/%dx%d", page.path, viewport.width, viewport.height), func(t *testing.T) {
				actions := []chromedp.Action[chromedp.Void]{setViewport(viewport.width, viewport.height), emulateLayoutColorScheme("dark")}
				if strings.HasPrefix(page.path, "/debug/") {
					actions = append(actions, setBrowserAuthorization(e2eOperatorToken))
				}
				actions = append(actions, chromedp.Navigate(baseURL+page.path), chromedp.WaitReady("body"))
				if strings.HasPrefix(page.path, "/debug/") {
					actions = append(actions, setBrowserAuthorization(""))
				}
				if err := chromedp.Do(ctx, actions...); err != nil {
					t.Fatal(err)
				}
				initialCLS, err := chromedp.Run(ctx, chromedp.Evaluate[struct {
					Score  float64
					Shifts []string
				}](`new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => {
const score = window.__countriesCLS || 0;
const shifts = window.__countriesLayoutShifts || [];
window.__countriesCLS = 0;
window.__countriesLayoutShifts = [];
resolve({score, shifts});
})))`, chromedp.EvalAwaitPromise))
				if err != nil {
					t.Fatalf("initial layout shift evaluation: %v", err)
				}
				if initialCLS.Score >= 0.1 {
					t.Errorf("initial page-load layout shift score >= 0.1: %.3f; shifts: %s", initialCLS.Score, strings.Join(initialCLS.Shifts, "; "))
				}
				for _, theme := range []string{"theme-dark", "theme-light", "theme-auto"} {
					colorSchemes := []string{"dark"}
					if theme == "theme-auto" {
						colorSchemes = []string{"dark", "light"}
					}
					for _, colorScheme := range colorSchemes {
						for _, direction := range []string{"ltr", "rtl"} {
							if err := chromedp.Do(ctx, emulateLayoutColorScheme(colorScheme)); err != nil {
								t.Fatalf("%s system-%s color scheme: %v", theme, colorScheme, err)
							}
							if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf(`(() => {
document.documentElement.classList.remove('theme-dark', 'theme-light', 'theme-auto');
document.documentElement.classList.add('%s');
document.documentElement.dir = '%s';
document.documentElement.lang = '%s';
return true;
})()`, theme, direction, map[bool]string{true: "ar", false: "en"}[direction == "rtl"]))); err != nil {
								t.Fatal(err)
							}
							if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`, chromedp.EvalAwaitPromise)); err != nil {
								t.Fatalf("%s system-%s %s theme settle: %v", theme, colorScheme, direction, err)
							}
							issues, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](layoutIssuesScript, chromedp.EvalAwaitPromise))
							if err != nil {
								t.Fatalf("%s system-%s %s layout evaluation: %v", theme, colorScheme, direction, err)
							}
							if len(issues) > 0 {
								t.Errorf("%s system-%s %s layout: %s", theme, colorScheme, direction, strings.Join(issues, "; "))
							}
							contrast, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`axe.run(document, {runOnly: {type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']}}).then(result => result.violations.filter(violation => violation.id === 'color-contrast').flatMap(violation => violation.nodes.map(node => {
  const element = document.querySelector(node.target[0]);
  const style = element ? getComputedStyle(element) : null;
  return violation.id + ': ' + node.target.join(', ') + ' ' + node.failureSummary + (style ? ' computed=' + JSON.stringify({htmlClass: document.documentElement.className, text: style.color, background: style.backgroundColor, paletteText: getComputedStyle(document.documentElement).getPropertyValue('--color-text'), swaggerText: getComputedStyle(document.documentElement).getPropertyValue('--swagger-text')}) : '');
})))`, chromedp.EvalAwaitPromise))
							if err != nil {
								t.Fatalf("%s system-%s %s axe-core: %v", theme, colorScheme, direction, err)
							}
							if len(contrast) > 0 {
								t.Errorf("%s system-%s %s contrast: %s", theme, colorScheme, direction, strings.Join(contrast, "; "))
							}
						}
					}
				}
				if viewport.width < 768 {
					if err := chromedp.Do(ctx, chromedp.Click(".nav-toggle")); err != nil {
						t.Fatalf("open navigation drawer: %v", err)
					}
					drawerIssues, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
const panel = document.querySelector('.nav-panel'), primary = document.querySelector('#navigation');
if (!panel || !primary) return ['navigation drawer or primary navigation is missing'];
const panelRect = panel.getBoundingClientRect();
const links = [...panel.querySelectorAll('a[href]')].length;
const primaryLinks = [...primary.querySelectorAll('a[href]')].length;
const issues = [];
if (Math.abs(panelRect.height - innerHeight) > 1) issues.push('navigation drawer does not cover viewport height');
if (links !== primaryLinks) issues.push('navigation drawer does not list every navigation link');
return issues;
})()`))
					if err != nil {
						t.Fatal(err)
					}
					if len(drawerIssues) > 0 {
						t.Errorf("navigation drawer: %s", strings.Join(drawerIssues, "; "))
					}
				}
			})
		}
	}
	consoleMu.Lock()
	defer consoleMu.Unlock()
	if len(consoleIssues) > 0 {
		t.Errorf("browser console reported errors or warnings: %s", strings.Join(consoleIssues, "; "))
	}
}

func TestTier4ComponentGalleryStates(t *testing.T) {
	ctx := browserContext(t)
	if err := chromedp.Do(ctx, setViewport(1280, 800), setBrowserAuthorization(e2eOperatorToken), chromedp.Navigate(baseURL+"/debug/components"), chromedp.WaitReady("body"), setBrowserAuthorization("")); err != nil {
		t.Fatal(err)
	}
	issues, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
const issues = [];
for (const selector of ['.btn-sm', '.btn-lg', '.btn-xl', '.input-sm', '.input-lg', '.tile-sm', '.tile-lg', '.tile-xl', '.toggle-sm', '.toggle-lg', '.icon-sm', '.icon-lg', '.icon-xl']) {
  if (!document.querySelector(selector)) issues.push('missing gallery size ' + selector);
}
for (const [state, count] of [['empty', 0], ['one', 1], ['many', 25]]) {
  const table = document.querySelector('[data-gallery-table="' + state + '"]');
  if (!table || table.tBodies[0].rows.length !== count) issues.push('incorrect ' + state + ' table state');
}
const indeterminate = document.querySelector('[data-indeterminate]');
if (indeterminate) indeterminate.indeterminate = true;
if (!indeterminate?.indeterminate) issues.push('checkbox indeterminate state is missing');
for (const status of ['status-ok', 'status-warning', 'status-error', 'status-info', 'status-neutral']) if (!document.querySelector('.status.' + status)) issues.push('missing status state ' + status);
for (const type of ['toast-success', 'toast-info', 'toast-warning', 'toast-error']) if (!document.querySelector('.toast-visible.' + type)) issues.push('missing visible toast state ' + type);
for (const size of ['sm', 'lg', 'xl']) if (!document.querySelector('.tile-' + size)) issues.push('missing tile size ' + size);
return issues;
})()`))
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) > 0 {
		t.Fatalf("component gallery: %s", strings.Join(issues, "; "))
	}
	if err := chromedp.Do(ctx, setViewport(320, 640)); err != nil {
		t.Fatalf("set 200%% text zoom viewport: %v", err)
	}
	stressValues, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
document.documentElement.style.fontSize = '200%';
document.querySelector('.page-header p').textContent = 'A deliberately long translated description for the component gallery that must wrap cleanly across narrow mobile layouts without clipping any words or controls.';
const values = [...document.querySelectorAll('.code-content')].map(element => element.textContent.trim());
return values.some(value => value.endsWith('.onion') && value.length === 62) && values.some(value => value.startsWith('adm_') && value.length === 64) && document.querySelector('.break-anywhere')?.textContent.trim().length === 64 && document.querySelector('.page-header p').textContent.length >= 120;
	})()`))
	if err != nil {
		t.Fatalf("apply 200%% text zoom and verify stress values: %v", err)
	}
	if !stressValues {
		t.Fatal("component gallery is missing a longest-value or translation stress case")
	}
	stressIssues, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](layoutIssuesScript, chromedp.EvalAwaitPromise))
	if err != nil {
		t.Fatalf("200%% text zoom layout evaluation: %v", err)
	}
	if len(stressIssues) > 0 {
		t.Errorf("200%% text zoom stress layout: %s", strings.Join(stressIssues, "; "))
	}
	modalOpened, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
const trigger = document.querySelector('[data-modal-open]');
if (!(trigger instanceof HTMLAnchorElement)) return false;
trigger.click();
return true;
})()`))
	if err != nil || !modalOpened {
		t.Fatalf("activate component modal: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible("dialog.modal[open]")); err != nil {
		t.Fatalf("open component modal: %v", err)
	}
	modal, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
const dialog = document.querySelector('dialog.modal');
const issues = [];
if (!dialog?.matches(':modal')) issues.push('dialog is not modal');
if (dialog?.getAttribute('aria-modal') !== 'true') issues.push('dialog has no aria-modal');
if (!dialog?.getAttribute('aria-labelledby') || !document.getElementById(dialog.getAttribute('aria-labelledby'))) issues.push('dialog title is not associated');
if (!dialog?.contains(document.activeElement)) issues.push('initial focus is outside dialog');
return issues;
})()`))
	if err != nil {
		t.Fatal(err)
	}
	if len(modal) > 0 {
		t.Errorf("modal open state: %s", strings.Join(modal, "; "))
	}
	if err := chromedp.Do(ctx, chromedp.KeyEvent(kb.Escape), chromedp.WaitNotPresent("dialog.modal[open]")); err != nil {
		t.Fatalf("close component modal with Escape: %v", err)
	}
	focusRestored, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(document.activeElement.matches('[data-modal-open]')))))`, chromedp.EvalAwaitPromise))
	if err != nil {
		t.Fatal(err)
	}
	if !focusRestored {
		t.Error("closing the modal did not restore focus to its trigger")
	}
	stepCtx, stepCancel := context.WithTimeout(ctx, 10*time.Second)
	modalReopened, err := chromedp.Run(stepCtx, chromedp.Evaluate[bool](`(() => {
const trigger = document.querySelector('[data-modal-open]');
if (!(trigger instanceof HTMLAnchorElement)) return false;
trigger.click();
return true;
})()`))
	if err == nil && modalReopened {
		err = chromedp.Do(stepCtx, chromedp.WaitVisible("dialog.modal[open]"))
	}
	stepCancel()
	if err != nil || !modalReopened {
		t.Fatalf("reopen component modal for Cancel: %v", err)
	}
	stepCtx, stepCancel = context.WithTimeout(ctx, 10*time.Second)
	err = chromedp.Do(stepCtx, chromedp.Focus("dialog.modal form[method=dialog] .btn-secondary"), chromedp.KeyEvent(kb.Enter))
	stepCancel()
	if err != nil {
		t.Fatalf("activate component modal Cancel: %v", err)
	}
	stepCtx, stepCancel = context.WithTimeout(ctx, 5*time.Second)
	err = chromedp.Do(stepCtx, chromedp.WaitNotPresent("dialog.modal[open]"))
	stepCancel()
	if err != nil {
		t.Fatalf("wait for component modal Cancel: %v", err)
	}
	popoverOpened, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
const trigger = document.querySelector('button[popovertarget]');
if (!(trigger instanceof HTMLButtonElement)) return false;
trigger.click();
return true;
})()`))
	if err != nil || !popoverOpened {
		t.Fatalf("open component popover: %v", err)
	}
	popoverOpen, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`Boolean(document.querySelector('[popover]:popover-open'))`))
	if err != nil {
		t.Fatal(err)
	}
	if !popoverOpen {
		t.Error("popover did not enter the open state")
	}
}

const layoutIssuesScript = `new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => {
  const issues = [];
  const visible = element => {
    const style = getComputedStyle(element);
    return !element.closest('[aria-hidden="true"], [inert], details:not([open]) > :not(summary)') && style.display !== 'none' && style.visibility !== 'hidden' && Number(style.opacity) !== 0 && element.getClientRects().length > 0;
  };
  const elements = [...document.querySelectorAll('body *')].filter(visible);
  const width = document.documentElement.clientWidth;
  const rootOverflowX = document.documentElement.style.overflowX;
  const bodyOverflowX = document.body.style.overflowX;
  document.documentElement.style.overflowX = 'visible';
  document.body.style.overflowX = 'visible';
  if (document.documentElement.scrollWidth > width || document.body.scrollWidth > width) {
    const contributors = elements.filter(element => {
      const rect = element.getBoundingClientRect();
      return element.clientWidth && (element.scrollWidth > element.clientWidth + 1 || rect.left < -1 || rect.right > width + 1);
    }).slice(0, 8).map(element => element.tagName.toLowerCase() + (element.id ? '#' + element.id : '') + (typeof element.className === 'string' && element.className ? '.' + element.className.trim().replace(/\s+/g, '.') : '') + '[box=' + element.getBoundingClientRect().left.toFixed(1) + ':' + element.getBoundingClientRect().right.toFixed(1) + ',scroll=' + element.scrollWidth + '/' + element.clientWidth + ']');
    issues.push('horizontal overflow: viewport=' + width + ', document=' + document.documentElement.scrollWidth + ', body=' + document.body.scrollWidth + ', contributors=' + contributors.join(', '));
  }
  for (const element of elements) {
    if (element.matches('.skip-link:not(:focus), .nav-panel, .nav-overlay, [hidden], [aria-hidden="true"]')) continue;
    if (element.closest('.nav-panel') && !document.querySelector('#nav-toggle')?.checked) continue;
    if (element.closest('.table-wrapper') && !element.matches('.table-wrapper')) continue;
    if (element.closest('.code-content') && !element.matches('.code-content')) continue;
    if (element.closest('.CodeMirror-scroll') && !element.matches('.CodeMirror-scroll')) continue;
    if (element.closest('.CodeMirror-hscrollbar') && !element.matches('.CodeMirror-hscrollbar')) continue;
    if (element.matches('.CodeMirror textarea')) continue;
    const rect = element.getBoundingClientRect();
    if (rect.width && (rect.left < -1 || rect.right > width + 1)) {
      const ancestry = [];
      for (let current = element, depth = 0; current && depth < 4; current = current.parentElement, depth++) ancestry.push(current.tagName.toLowerCase() + (typeof current.className === 'string' && current.className ? '.' + current.className.trim().replace(/\s+/g, '.') : ''));
      const detail = element.closest('#graphiql') ? ' path=' + ancestry.join('<') + ' html=' + element.outerHTML.slice(0, 120) : '';
      issues.push('element outside viewport: ' + element.tagName.toLowerCase() + (element.id ? '#' + element.id : '') + (typeof element.className === 'string' && element.className ? '.' + element.className.trim().replace(/\s+/g, '.') : '') + ' [' + rect.left.toFixed(1) + ', ' + rect.right.toFixed(1) + ']' + detail);
    }
    if (element.matches('select') && element.options.length === 0) issues.push('select without options: ' + (element.id || element.name || 'unnamed'));
    if (element.matches('input:not([type="hidden"]), select, textarea') && !element.labels?.length && !element.getAttribute('aria-label') && !element.getAttribute('aria-labelledby')) issues.push('unlabeled control: ' + (element.id || element.name || element.tagName));
  }
  for (const part of document.querySelectorAll('.toggle-track, .tile, .segmented-option')) {
    const rect = part.getBoundingClientRect();
    const parent = part.parentElement?.getBoundingClientRect();
    if (visible(part) && (!rect.width || !rect.height)) issues.push('zero-size custom control: ' + part.className);
    if (visible(part) && parent && (rect.left < parent.left - 1 || rect.right > parent.right + 1 || rect.top < parent.top - 1 || rect.bottom > parent.bottom + 1)) issues.push('custom control outside container: ' + part.className);
  }
  const rawKey = /^[a-z][a-z0-9_-]*(\.[a-z0-9_-]+){2,}$/i;
  const placeholder = /(?:TODO|FIXME|Lorem ipsum|CHANGE_ME|placeholder text|coming soon|\{\{[^}]+\}\})/i;
  for (const node of document.querySelectorAll('body *')) {
    if (!visible(node) || node.children.length) continue;
    const text = node.textContent.trim();
    if (rawKey.test(text) && !/^go\d+(?:\.\d+)+$/i.test(text)) issues.push('raw translation key: ' + text);
    if (placeholder.test(text)) issues.push('placeholder text: ' + text.slice(0, 60));
  }
  const minimum = window.matchMedia('(min-width: 768px)').matches ? 24 : 44;
  const controls = [...document.querySelectorAll('a[href], button, input:not([type="hidden"]):not(.nav-checkbox), select, textarea, [role="button"], .toggle, .check, .nav-toggle, .nav-close')];
  for (const control of controls) {
    if (!visible(control)) continue;
    if (control.closest('.nav-panel') && !document.querySelector('#nav-toggle')?.checked) continue;
    const target = control.matches('input[type="checkbox"], input[type="radio"]') && control.closest('.check, .toggle') ? control.closest('.check, .toggle') : control;
    if (control.matches('.CodeMirror textarea')) continue;
    const rect = target.getBoundingClientRect();
    if (rect.width + 1 < minimum || rect.height + 1 < minimum) {
      const name = control.getAttribute('aria-label') || control.textContent.trim().slice(0, 30) || control.tagName;
      const selector = control.id ? '#' + control.id : '.' + [...control.classList].join('.');
      issues.push('small hit target: ' + name + ' ' + selector + ' [' + rect.width.toFixed(1) + 'x' + rect.height.toFixed(1) + ']');
    }
  }
  const focusTarget = controls.find(control => visible(control) && !control.disabled && !(control.closest('.nav-panel') && !document.querySelector('#nav-toggle')?.checked));
  if (focusTarget) {
    focusTarget.focus({preventScroll: true, focusVisible: true});
    const focusStyle = getComputedStyle(focusTarget);
    if (!focusTarget.matches(':focus-visible') || focusStyle.outlineStyle === 'none' && focusStyle.boxShadow === 'none') issues.push('keyboard focus indicator is missing');
    focusTarget.blur();
  }
  if (location.pathname === '/debug/components') {
    const sizeValue = element => getComputedStyle(element).minBlockSize;
    const rem = Number.parseFloat(getComputedStyle(document.documentElement).fontSize);
    const px = value => value * rem;
    const expectedSmall = px(window.matchMedia('(min-width: 768px)').matches ? 2 : 2.75);
    for (const selector of ['.btn-sm', '.input-sm', '.tile-sm']) {
      const element = document.querySelector(selector);
      if (element && Math.abs(Number.parseFloat(sizeValue(element)) - expectedSmall) > 1) issues.push(selector + ' has the wrong responsive control height: ' + sizeValue(element));
    }
    for (const [selector, height] of [['.btn-lg', 3.25], ['.input-lg', 3.25], ['.tile-lg', 3.25], ['.btn-xl', 3.75], ['.tile-xl', 3.75]]) {
      const element = document.querySelector(selector);
      if (element && Math.abs(Number.parseFloat(sizeValue(element)) - px(height)) > 1) issues.push(selector + ' has the wrong declared control height: ' + sizeValue(element));
    }
    for (const [selector, size] of [['.icon-sm', 1], ['.icon:not([class~="icon-sm"]):not([class~="icon-lg"]):not([class~="icon-xl"])', 1.25], ['.icon-lg', 1.5], ['.icon-xl', 2]]) {
      const element = document.querySelector(selector);
      if (element && (Math.abs(element.getBoundingClientRect().width - px(size)) > 1 || Math.abs(element.getBoundingClientRect().height - px(size)) > 1)) issues.push(selector + ' has the wrong icon size');
    }
  }
  const textElements = elements.filter(element => !element.matches('.skip-link:not(:focus), .CodeMirror textarea') && element.matches('h1, h2, h3, h4, p, label, button, input, select, textarea, a[href], [role="button"]'));
  for (let left = 0; left < textElements.length; left++) {
    const first = textElements[left], a = first.getBoundingClientRect();
    for (let right = left + 1; right < textElements.length; right++) {
      const second = textElements[right];
      if (first.contains(second) || second.contains(first) || first.closest('.nav-panel, .cookie-banner, .toast-container') || second.closest('.nav-panel, .cookie-banner, .toast-container')) continue;
      const b = second.getBoundingClientRect();
      if (Math.min(a.right, b.right) - Math.max(a.left, b.left) > 1 && Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top) > 1) {
        const describe = element => element.tagName.toLowerCase() + (element.id ? '#' + element.id : '') + (typeof element.className === 'string' && element.className ? '.' + element.className.trim().replace(/\s+/g, '.') : '');
        issues.push('overlapping content: ' + describe(first) + ' [' + a.left.toFixed(1) + ', ' + a.right.toFixed(1) + ', ' + a.top.toFixed(1) + ', ' + a.bottom.toFixed(1) + '] and ' + describe(second) + ' [' + b.left.toFixed(1) + ', ' + b.right.toFixed(1) + ', ' + b.top.toFixed(1) + ', ' + b.bottom.toFixed(1) + ']');
      }
    }
  }
  const gaps = [...document.querySelectorAll('.card, .section, .button-row')];
  for (const element of gaps) {
    const next = element.nextElementSibling;
    if (!next || !visible(element) || !visible(next)) continue;
    const a = element.getBoundingClientRect(), b = next.getBoundingClientRect();
    if (Math.abs(a.bottom - b.top) < 0.5 && a.width && b.width) issues.push('zero gap after ' + element.className);
  }
  document.documentElement.style.overflowX = rootOverflowX;
  document.body.style.overflowX = bodyOverflowX;
  resolve([...new Set(issues)]);
})))`
