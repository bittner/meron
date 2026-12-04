import { afterEach, beforeEach, expect, it, mock } from 'bun:test'

let confirmed = true
let confirmCalls = 0
mock.module('../states/ui', () => ({
  confirmAction: () => {
    confirmCalls++
    return Promise.resolve(confirmed)
  },
  showToast: () => {},
}))

const { pickFiles, downloadFile } = await import('./webTransfer')

type Sent = { url: string; files: File[]; cancel: boolean }
let sent: Sent[] = []
const realFetch = globalThis.fetch
const realClick = HTMLInputElement.prototype.click
let choose: (input: HTMLInputElement) => void

beforeEach(() => {
  sent = []
  confirmed = true
  confirmCalls = 0
  ;(navigator as any).userActivation = { isActive: true }
  document.hasFocus = () => true
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    const form = init.body as FormData
    sent.push({ url, files: form.getAll('file') as File[], cancel: form.has('cancel') })
    return new Response(null, { status: 204 })
  }) as typeof fetch
  HTMLInputElement.prototype.click = function (this: HTMLInputElement) {
    choose(this)
  }
})

afterEach(() => {
  globalThis.fetch = realFetch
  HTMLInputElement.prototype.click = realClick
})

const request = { url: '/transfer/upload/t', title: 'Import', accept: '.ics', multiple: false }

it('uploads the chosen file', async () => {
  let accept = ''
  choose = (input) => {
    accept = input.accept
    Object.defineProperty(input, 'files', { value: [new File(['x'], 'a.ics')] })
    input.dispatchEvent(new Event('change'))
  }
  await pickFiles(request)
  expect(accept).toBe('.ics')
  expect(sent).toHaveLength(1)
  expect(sent[0].url).toBe('/transfer/upload/t')
  expect(sent[0].files.map((file) => file.name)).toEqual(['a.ics'])
  expect(confirmCalls).toBe(0)
})

it('tells the server when the chooser is cancelled', async () => {
  choose = (input) => input.dispatchEvent(new Event('cancel'))
  await pickFiles(request)
  expect(sent).toEqual([{ url: '/transfer/upload/t', files: [], cancel: true }])
})

it('asks for a click first when the last one no longer counts', async () => {
  ;(navigator as any).userActivation = { isActive: false }
  confirmed = false
  choose = () => {
    throw new Error('chooser shown without a click')
  }
  await pickFiles(request)
  expect(confirmCalls).toBe(1)
  expect(sent[0].cancel).toBe(true)
})

it('leaves the request to the tab in front', async () => {
  document.hasFocus = () => false
  await pickFiles(request)
  expect(sent).toHaveLength(0)
})

it('downloads an offered file through a link', () => {
  const clicked: { href: string; download: string }[] = []
  const realAnchorClick = HTMLAnchorElement.prototype.click
  HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
    clicked.push({ href: this.getAttribute('href') ?? '', download: this.download })
  }
  try {
    downloadFile({ url: '/transfer/download/t', name: 'backup.json' })
  } finally {
    HTMLAnchorElement.prototype.click = realAnchorClick
  }
  expect(clicked).toEqual([{ href: '/transfer/download/t', download: 'backup.json' }])
})
