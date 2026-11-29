(() => {
  const mount = document.getElementById('graphiql');
  const graphiql = window.GraphiQL;
  if (!mount || !window.React || !window.ReactDOM || !graphiql || typeof graphiql.createFetcher !== 'function') return;

  const setTheme = () => {
    document.body.classList.remove('graphiql-dark', 'graphiql-light');
    const theme = document.documentElement.className;
    const dark = theme.includes('theme-dark');
    const light = theme.includes('theme-light');
    if (dark) document.body.classList.add('graphiql-dark');
    if (light) document.body.classList.add('graphiql-light');
    const container = mount.querySelector('.graphiql-container');
    container?.classList.toggle('theme-dark', dark);
    container?.classList.toggle('theme-light', light);
    const editor = mount.querySelector('.graphiql-container textarea');
    if (editor && !editor.getAttribute('aria-label') && mount.dataset.editorLabel) editor.setAttribute('aria-label', mount.dataset.editorLabel);
    for (const panel of mount.querySelectorAll('.graphiql-editor-tool')) {
      const rect = panel.getBoundingClientRect();
      const hidden = rect.width === 0 || rect.height === 0 || rect.left < 0 || rect.top < 0 || rect.right > innerWidth || rect.bottom > innerHeight;
      panel.setAttribute('aria-hidden', String(hidden));
      if (hidden) panel.setAttribute('inert', '');
      else panel.removeAttribute('inert');
    }
  };

  setTheme();
  new MutationObserver(setTheme).observe(document.documentElement, { attributes: true, attributeFilter: ['class'] });
  new MutationObserver(setTheme).observe(mount, { attributes: true, childList: true, subtree: true, attributeFilter: ['class', 'style', 'hidden'] });

  const fetcher = graphiql.createFetcher({ url: mount.dataset.endpoint });
  window.ReactDOM.render(
    window.React.createElement(graphiql, {
      fetcher,
      defaultQuery: mount.dataset.defaultQuery,
      defaultEditorToolsVisibility: false,
    }),
    mount,
  );
  setTheme();
})();
