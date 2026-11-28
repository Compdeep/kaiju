import { marked } from 'marked'
import DOMPurify from 'dompurify'
import { ref } from 'vue'

/**
 * Turning a model's reply into HTML, safely.
 *
 * A reply is markdown, and markdown carries raw HTML through by design — marked
 * does not strip it and has not offered to since version 5. So whatever the
 * model writes lands in the page as live elements, and a model's wording is
 * shaped by what it read: a fetched web page, an extracted attachment, host
 * telemetry. A page that tells the model to answer with an image tag carrying an
 * onerror attribute gets script running on this origin, where the sign-in token
 * is readable and every route is reachable as whoever is signed in.
 *
 * So the output is sanitised before it reaches the page. Sanitising the output
 * rather than escaping the input is what keeps the formatting: tables, code
 * blocks, links and emphasis all still render, and only the constructs that can
 * execute are removed.
 *
 * The application's own dashboard already does the equivalent — its formatVerdict
 * escapes the three characters before adding markup — which is why this was the
 * only surface with the hole.
 */

// What survives. Everything markdown produces, and nothing that runs.
//
// Written out rather than left to the default so that widening it is a decision
// somebody makes on purpose. No `script`, no `style`, no `iframe`, no `object`,
// no `embed`, no `form`, and no event-handler attributes of any kind.
const ALLOWED_TAGS = [
  'p', 'br', 'hr', 'span', 'div',
  'h1', 'h2', 'h3', 'h4', 'h5', 'h6',
  'strong', 'em', 'b', 'i', 'u', 's', 'del', 'ins', 'mark', 'sub', 'sup',
  'ul', 'ol', 'li',
  'blockquote', 'pre', 'code', 'kbd', 'samp', 'var',
  'a', 'img',
  'table', 'thead', 'tbody', 'tfoot', 'tr', 'th', 'td', 'caption', 'colgroup', 'col',
  'details', 'summary', 'dl', 'dt', 'dd',
]

// Attributes that carry no behaviour. `class` is here because the code
// highlighter marks up its output with it, and dropping it would leave every
// code block unstyled.
const ALLOWED_ATTR = ['href', 'src', 'alt', 'title', 'class', 'width', 'height', 'align', 'colspan', 'rowspan', 'start', 'open', 'lang', 'dir']

const CONFIG = {
  ALLOWED_TAGS,
  ALLOWED_ATTR,
  // A link or an image may name only these ways of fetching. Without this a
  // javascript: address in an href would survive, since href is allowed.
  ALLOWED_URI_REGEXP: /^(?:https?|mailto|tel|data:image\/(?:png|jpe?g|gif|webp|svg\+xml);base64,):/i,
  // Nothing outside the fragment: no <html>, <head> or <body> wrapper is added,
  // and none is accepted.
  WHOLE_DOCUMENT: false,
  // Return a string, which is what v-html takes.
  RETURN_DOM: false,
  RETURN_DOM_FRAGMENT: false,
}

/**
 * The same text renders to the same HTML, so it is parsed once.
 *
 * This is called from templates, and a function called from a template re-runs on
 * every render of that component. While a reply streams, every event re-rendered
 * the whole message list and sent every message through marked and DOMPurify
 * again — including the ones that had not changed since the page loaded. Parsing
 * is not cheap and sanitising builds a DOM to do it.
 *
 * Keyed on the text itself rather than a message id, because a streaming reply
 * changes under one id and must not serve a stale body. The entry for the
 * previous chunk is simply never asked for again.
 *
 * Bounded, because a long session streaming a long reply would otherwise hold
 * every intermediate chunk of it. Oldest out first: Map preserves insertion
 * order, so the first key is the least recently added.
 */
const RENDER_CACHE_MAX = 240
const renderCache = new Map()

/**
 * desc: Render markdown to HTML that is safe to put in the page.
 * @param {string} text - the reply, as markdown
 * @returns {string} HTML with every executable construct removed
 */
export function renderMarkdown(text) {
  if (!text) return ''
  const hit = renderCache.get(text)
  if (hit !== undefined) return hit
  const { body, formulas } = takeMath(text)
  // Reading mathReady here makes a template that called this render again once
  // KaTeX has arrived. Until then the formulas show as the text they were.
  if (formulas.length && !mathReady.value) {
    loadKatex()
    return DOMPurify.sanitize(marked.parse(text), CONFIG)
  }
  let html = DOMPurify.sanitize(marked.parse(body), CONFIG)
  if (formulas.length) html = putMath(html, formulas)
  if (renderCache.size >= RENDER_CACHE_MAX) {
    renderCache.delete(renderCache.keys().next().value)
  }
  renderCache.set(text, html)
  return html
}

/**
 * Formulas.
 *
 * A model writes maths as LaTeX between \( \) or $ $ in a line and \[ \] or
 * $$ $$ on its own. Markdown reads the backslashes as escapes and the
 * underscores as emphasis, so a formula left to marked comes out mangled. Each
 * one is taken out before marked runs, a placeholder stands in its place, and
 * KaTeX draws it into the HTML afterwards. Code is left alone: a $ in a shell
 * line is not maths.
 *
 * KaTeX is loaded only when a reply has a formula, so a chat with none never
 * downloads it.
 *
 * What KaTeX writes is sanitised too, on its own, because it needs what the
 * reply's HTML must not have: inline style for sizes and positions, and SVG and
 * MathML elements. DOMPurify's own profiles for those carry no script and no
 * event handlers. KaTeX runs untrusted: `trust` off, so \href, \url,
 * \includegraphics and \htmlData are refused; expansion and sizes are bounded,
 * so a formula written to make the page loop or swell cannot.
 */
export const mathReady = ref(false)
let katex = null
let loading = null

function loadKatex() {
  if (loading) return loading
  loading = Promise.all([import('katex'), import('katex/dist/katex.min.css')])
    .then(([m]) => { katex = m.default; mathReady.value = true })
    .catch(() => { loading = null })
  return loading
}

const KATEX_OPTIONS = {
  trust: false,
  strict: 'ignore',
  throwOnError: false,
  maxExpand: 200,
  maxSize: 20,
  output: 'htmlAndMathml',
}

const MATH_HTML = { USE_PROFILES: { html: true, svg: true, mathMl: true } }

// Code first, so its $ and \( are passed over: fenced blocks, then inline code.
const CODE = /(?:^|\n)(```|~~~)[\s\S]*?(?:\n\1[^\n]*|$)|`[^`\n]*`/g
// Display first, so $$ is not read as two empty $ formulas. An inline $ opens
// before a non-space and closes after one, and not before a digit, so "costs
// $5 and $10" stays money.
const MATH = /\$\$([\s\S]+?)\$\$|\\\[([\s\S]+?)\\\]|\\\(([\s\S]+?)\\\)|(?<![\\$\w])\$(?![\s$])((?:\\.|[^$\\\n])+?)(?<!\s)\$(?![\d$])/g
const MARK = 'KJMATHQ'

export function takeMath(text) {
  const formulas = []
  const take = s => s.replace(MATH, (m, dd, sq, rd, d) => {
    const display = dd !== undefined || sq !== undefined
    const tex = (dd ?? sq ?? rd ?? d).trim()
    if (!tex) return m
    formulas.push({ tex, display })
    return MARK + (formulas.length - 1) + 'Z'
  })
  let body = ''
  let at = 0
  for (const c of text.matchAll(CODE)) {
    body += take(text.slice(at, c.index)) + c[0]
    at = c.index + c[0].length
  }
  body += take(text.slice(at))
  return { body, formulas }
}

function putMath(html, formulas) {
  const draw = f => {
    let out
    try {
      out = katex.renderToString(f.tex, { ...KATEX_OPTIONS, displayMode: f.display })
    } catch {
      return escapeHtml(f.tex)
    }
    out = DOMPurify.sanitize(out, MATH_HTML)
    return f.display ? '<div class="math-display">' + out + '</div>' : out
  }
  // A display formula alone in its paragraph replaces the paragraph, so a
  // block does not sit inside a <p>.
  return html
    .replace(new RegExp('<p>' + MARK + '(\\d+)Z</p>', 'g'), (m, i) =>
      formulas[i]?.display ? draw(formulas[i]) : m)
    .replace(new RegExp(MARK + '(\\d+)Z', 'g'), (m, i) => formulas[i] ? draw(formulas[i]) : m)
}

function escapeHtml(s) {
  return s.replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c])
}
