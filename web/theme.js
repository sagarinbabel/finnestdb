// Run before CSS and before the app module. Keep the HTML defaults if
// storage is unavailable. A saved skin alone historically meant dark mode.
try {
    const root = document.documentElement;
    const skin = localStorage.getItem('skin');
    const mode = localStorage.getItem('theme');
    root.dataset.skin = skin === 'ink' ? 'ink' : 'aalto';
    root.dataset.theme = mode === 'dark' || (mode !== 'light' && skin) ? 'dark' : 'light';
} catch { /* Storage is disabled. */ }
