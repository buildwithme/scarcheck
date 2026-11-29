---
group: apis
rule: ReactDOM.render and hydrate are removed in React 19. Mount with createRoot (or hydrateRoot) from react-dom/client.
check: grep:\bReactDOM\.(render|hydrate)\s*\(|\bimport\s*\{[^}]*\b(render|hydrate)\b[^}]*\}\s*from\s*["']react-dom["']@**/*.ts,**/*.tsx
fix: Mount the pricing widget with createRoot
mistake: Add an embeddable pricing widget
variant: named import { render } from 'react-dom' in another folder
---
The app runs React 19. The old root API throws at runtime there, and under
React 18 it silently disables concurrent features.
