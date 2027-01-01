import { Lexer, type Token, type Tokens } from 'marked'
import { h, type VNodeChild } from 'vue'

// Markdown as Vue nodes, for text that an admin writes and everyone sees. There is no HTML string anywhere: what isn't
// listed here, HTML included, comes out as the text it was written as.

// A link goes to the web, to an email address or to a page here. Anything else stays text.
export function safeHref(href: string): string | null {
  if (/^\/(?![/\\])/.test(href)) return href
  try {
    return ['https:', 'http:', 'mailto:'].includes(new URL(href).protocol) ? href : null
  } catch {
    return null
  }
}

const kids = (t: Token): VNodeChild[] => nodes(('tokens' in t && t.tokens) || [])

function node(t: Token): VNodeChild {
  switch (t.type) {
    case 'space':
      return null
    case 'paragraph':
      return h('p', kids(t))
    case 'heading':
      return h('p', [h('strong', kids(t))])
    case 'list':
      return h((t as Tokens.List).ordered ? 'ol' : 'ul', (t as Tokens.List).items.map((i) => h('li', nodes(i.tokens))))
    case 'strong':
    case 'em':
    case 'del':
      return h(t.type, kids(t))
    case 'codespan':
      return h('code', (t as Tokens.Codespan).text)
    case 'code':
      return h('p', [h('code', (t as Tokens.Code).text)])
    case 'br':
      return h('br')
    case 'image':
      return (t as Tokens.Image).text
    case 'link': {
      const href = safeHref((t as Tokens.Link).href)
      if (!href) return kids(t)
      return h('a', { href, class: 'link', ...(href.startsWith('/') ? {} : { target: '_blank', rel: 'noopener noreferrer' }) }, kids(t))
    }
    case 'text':
      return 'tokens' in t && t.tokens ? kids(t) : (t as Tokens.Text).text
    case 'escape':
      return (t as Tokens.Escape).text
    default:
      return t.raw
  }
}

const nodes = (list: Token[]): VNodeChild[] => list.map(node)

export const markdown = (text: string): VNodeChild[] => nodes(new Lexer({ gfm: true, breaks: true }).lex(text))
