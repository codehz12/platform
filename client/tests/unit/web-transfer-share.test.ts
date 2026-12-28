import { describe, expect, it } from 'vitest'
import {
  WEB_DOWNLOAD_FRAGMENT_PARAM,
  WebTransferShareStore,
  extractWebDownloadFragment,
  parseWebTransferUrl,
  readWebDownloadFragment,
  takeWebDownloadFragment,
  type WebTransferFragmentTarget,
} from '../../src/app/web-transfer-share'

const URL_A = 'https://example.com/files/a.zip?x=1&y=2'
const URL_B = 'http://example.test/b.bin'

function encoded(url: string): string {
  return encodeURIComponent(url)
}

function fakeTarget(hash: string) {
  const location = { pathname: '/app', search: '?view=files', hash }
  const calls: Array<{ state: unknown; url: string | URL | null | undefined }> = []
  const history = {
    state: { existing: true } as unknown,
    replaceState(data: unknown, _unused: string, url?: string | URL | null): void {
      calls.push({ state: data, url })
      if (url === undefined || url === null) return
      const parsed = new URL(String(url), 'https://pwa.example')
      location.pathname = parsed.pathname
      location.search = parsed.search
      location.hash = parsed.hash
    },
  }
  const target: WebTransferFragmentTarget = { location, history }
  return { target, location, calls }
}

describe('web-transfer share URL parsing', () => {
  it('accepts only absolute http/https URLs and returns the trimmed original text', () => {
    expect(parseWebTransferUrl(URL_A)).toBe(URL_A)
    expect(parseWebTransferUrl(`  ${URL_B}  `)).toBe(URL_B)
    expect(parseWebTransferUrl('HTTPS://example.com/upper')).toBe(
      'HTTPS://example.com/upper',
    )
    for (const invalid of [
      '',
      '   ',
      'not a url',
      'javascript:alert(1)',
      'data:text/html,hi',
      'file:///etc/passwd',
      'ftp://example.com/a',
      'blob:https://example.com/id',
      'https://',
      undefined,
      null,
      7,
    ]) {
      expect(parseWebTransferUrl(invalid)).toBeUndefined()
    }
  })

  it('reads a web-download fragment and decodes its URL', () => {
    expect(WEB_DOWNLOAD_FRAGMENT_PARAM).toBe('web-download')
    expect(readWebDownloadFragment(`#web-download=${encoded(URL_A)}`)).toBe(URL_A)
    expect(readWebDownloadFragment({ hash: `#web-download=${encoded(URL_B)}` })).toBe(URL_B)
    expect(
      readWebDownloadFragment(`#view=files&web-download=${encoded(URL_A)}&x=1`),
    ).toBe(URL_A)
    // Only the fragment is inspected; malformed or non-http values are ignored.
    expect(readWebDownloadFragment('')).toBeUndefined()
    expect(readWebDownloadFragment('#other=1')).toBeUndefined()
    expect(readWebDownloadFragment('#web-download')).toBeUndefined()
    expect(readWebDownloadFragment('#web-download=%E0%A4%A')).toBeUndefined()
    expect(readWebDownloadFragment('#web-download=javascript%3Aalert(1)')).toBeUndefined()
    expect(readWebDownloadFragment('#web-download=file%3A%2F%2F%2Fetc%2Fpasswd')).toBeUndefined()
  })

  it('strips only web-download members and preserves #pair=...', () => {
    expect(extractWebDownloadFragment(`#web-download=${encoded(URL_A)}`)).toEqual({
      url: URL_A,
      hash: '',
      changed: true,
    })
    expect(
      extractWebDownloadFragment(`#pair=ONE-TIME&web-download=${encoded(URL_A)}`),
    ).toEqual({
      url: URL_A,
      hash: '#pair=ONE-TIME',
      changed: true,
    })
    expect(
      extractWebDownloadFragment(`#web-download=${encoded(URL_A)}&pair=ONE-TIME`),
    ).toEqual({
      url: URL_A,
      hash: '#pair=ONE-TIME',
      changed: true,
    })
    // Invalid URLs are still removed so they never linger in history.
    expect(extractWebDownloadFragment('#web-download=file%3A%2F%2F%2Fetc%2Fpasswd')).toEqual({
      hash: '',
      changed: true,
    })
    expect(extractWebDownloadFragment('#pair=ONE-TIME')).toEqual({
      hash: '#pair=ONE-TIME',
      changed: false,
    })
    expect(extractWebDownloadFragment('#web-download')).toEqual({
      hash: '',
      changed: true,
    })
  })

  it('clears the share member via replaceState without touching path/search/pair', () => {
    const { target, location, calls } = fakeTarget(
      `#web-download=${encoded(URL_A)}&pair=ONE-TIME`,
    )
    expect(takeWebDownloadFragment(target)).toBe(URL_A)
    expect(location.hash).toBe('#pair=ONE-TIME')
    expect(location.pathname).toBe('/app')
    expect(location.search).toBe('?view=files')
    expect(calls).toEqual([{ state: { existing: true }, url: '/app?view=files#pair=ONE-TIME' }])

    // A second call sees nothing to consume and does not rewrite history.
    expect(takeWebDownloadFragment(target)).toBeUndefined()
    expect(calls).toHaveLength(1)
  })

  it('clears invalid share fragments but returns no pending URL', () => {
    const { target, location, calls } = fakeTarget('#web-download=javascript%3Aalert(1)')
    expect(takeWebDownloadFragment(target)).toBeUndefined()
    expect(location.hash).toBe('')
    expect(calls).toHaveLength(1)

    const noShare = fakeTarget('#pair=ONE-TIME')
    expect(takeWebDownloadFragment(noShare.target)).toBeUndefined()
    expect(noShare.location.hash).toBe('#pair=ONE-TIME')
    expect(noShare.calls).toEqual([])
  })
})

describe('WebTransferShareStore', () => {
  it('stores one valid pending URL, peeks without consuming and consumes once', () => {
    const store = new WebTransferShareStore()
    store.setPendingWebDownload(URL_A)
    expect(store.peekWebDownload()).toBe(URL_A)
    expect(store.takeWebDownload()).toBe(URL_A)
    expect(store.peekWebDownload()).toBeUndefined()
    expect(store.takeWebDownload()).toBeUndefined()
  })

  it('ignores invalid URLs and clears on request', () => {
    const store = new WebTransferShareStore()
    store.setPendingWebDownload('javascript:alert(1)')
    expect(store.peekWebDownload()).toBeUndefined()
    store.setPendingWebDownload(URL_B)
    store.setPendingWebDownload('file:///etc/passwd')
    expect(store.peekWebDownload()).toBe(URL_B)
    store.clear()
    expect(store.peekWebDownload()).toBeUndefined()
  })
})
