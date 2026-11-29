import config from '../../site.config.mjs';
export const site = config;
export const origin = new URL(config.url).origin;
export const host = new URL(config.url).host;
/** A site path with the GitHub Pages base in front: url('/docs/') is '/scarline/docs/'. */
export const url = (path: string) => config.base + path;
export const abs = (path: string) => origin + url(path);
// One honest status line for every page that describes the CLI (review S6). Keep in step with cli/ as commands land.
const prerelease = `<div class="alert alert-info prerelease" role="note"><svg class="i" aria-hidden="true"><use href="#i-info"/></svg><div><div class="alert-title">Open source and early (v0.1).</div><div class="alert-body">Releases start with v0.1.0; you can also build it from the <a class="link" href="${config.repoUrl}" rel="noopener">GitHub repository</a>. Built today: <code>scar init</code>, <code>scar learn</code> (from a commit or a session, with command guards), <code>scar lessons</code> ls, show, verify, archive and restore, <code>scar check</code> (grep, file-absent, command), <code>scar compile</code>, hooks for Claude Code, Codex and pre-commit, and <code>scar doctor</code>. It works offline and sends nothing anywhere. Anything marked <span class="badge badge-sq">Planned</span> is not built.</div></div></div>`;
/** Fills {{repo}}, {{site_root}}, {{origin_enc}}, {{year}}, {{prerelease}} and {{planned}} in ported design HTML, and puts the base path in front of root-relative links. */
export const fill = (html: string) =>
  html.replaceAll('{{repo}}', config.repoUrl).replaceAll('{{site_root}}', origin + config.base).replaceAll('{{origin_enc}}', encodeURIComponent(origin + config.base))
    .replaceAll('{{prerelease}}', prerelease).replaceAll('{{planned}}', ' <span class="badge badge-sq">Planned</span>')
    .replaceAll('{{year}}', String(new Date().getFullYear()))
    .replace(/\b(href|src|srcset|action)="\/(?!\/)/g, `$1="${config.base}/`);

// Before paint: stored theme (hs-theme) or system, ?theme= and ?shot= overrides. Adds .js before paint so revealed content does not flash (R-N4); motion.css has a fail-safe if the modules never run.
export const themeInit = `(function(){var r=document.documentElement,s=null;r.classList.add('js');try{s=localStorage.getItem('hs-theme')}catch(e){}var p=new URLSearchParams(location.search),q=p.get('theme');var m=matchMedia('(prefers-color-scheme: dark)'),f=q==='light'||q==='dark'?q:s==='light'||s==='dark'?s:null;r.dataset.theme=f||(m.matches?'dark':'light');if(!f)m.addEventListener('change',function(e){try{if(localStorage.getItem('hs-theme'))return}catch(x){}r.dataset.theme=e.matches?'dark':'light'});if(p.has('shot'))r.classList.add('shot')})();`;
