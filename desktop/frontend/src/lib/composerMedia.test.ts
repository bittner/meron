import { afterEach, beforeEach, expect, it } from 'bun:test'
import {
  attachmentSrc,
  pickStagedFiles,
  sameAttachmentFile,
  stagedAttachment,
  uploadComposerFile,
} from './composerMedia'
import { setServedToWebBrowser } from './servedToWebBrowser'

const invoked: { command: string; payload: any }[] = []
const realFetch = globalThis.fetch
const realClick = HTMLInputElement.prototype.click
let uploads: { url: string; headers: Record<string, string>; body: unknown }[] = []
let chosen: File[] = []

beforeEach(() => {
  setServedToWebBrowser(false)
  invoked.length = 0
  uploads = []
  ;(window as any).go = {
    main: {
      App: {
        Invoke: async (command: string, payload: any) => {
          invoked.push({ command, payload })
          return { files: [{ key: 'k1.pdf', name: 'a.pdf', mime: 'application/pdf', size: 3, digest: 'd' }] }
        },
      },
    },
  }
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    uploads.push({ url, headers: init.headers as Record<string, string>, body: init.body })
    const file = init.body as File
    return Response.json({ key: `up-${file.name}`, name: file.name, mime: file.type, size: file.size, digest: 'x' })
  }) as typeof fetch
  HTMLInputElement.prototype.click = function (this: HTMLInputElement) {
    Object.defineProperty(this, 'files', { value: chosen })
    this.dispatchEvent(new Event('change'))
  }
})

afterEach(() => {
  setServedToWebBrowser(false)
  globalThis.fetch = realFetch
  HTMLInputElement.prototype.click = realClick
})

it('streams a file to the media folder and takes back its key', async () => {
  const file = new File(['hello'], 'notes 1.txt', { type: 'text/plain' })
  const staged = await uploadComposerFile(file)
  expect(staged.key).toBe('up-notes 1.txt')
  expect(uploads[0].url).toBe('/composer/upload?name=notes%201.txt')
  expect(uploads[0].headers['X-Meron-Upload']).toBe('1')
  expect(uploads[0].body).toBe(file)
})

it('has Go stage what the desktop picker picked', async () => {
  const files = await pickStagedFiles('Attach')
  expect(invoked).toEqual([{ command: 'system.pickFiles', payload: { title: 'Attach', stage: true } }])
  expect(files.map((file) => file.key)).toEqual(['k1.pdf'])
  expect(uploads).toHaveLength(0)
})

it('uploads what the browser picked in the web version', async () => {
  setServedToWebBrowser(true)
  chosen = [new File(['x'], 'a.txt', { type: 'text/plain' })]
  const files = await pickStagedFiles('Attach')
  expect(files.map((file) => file.key)).toEqual(['up-a.txt'])
  expect(invoked).toHaveLength(0)
})

it('shows a staged attachment from its file, and others from their data', () => {
  const staged = stagedAttachment({ key: 'e2ee/k.png', name: 'a.png', mime: 'image/png', size: 1, digest: 'd' })
  expect(attachmentSrc(staged)).toBe('/media/e2ee/k.png')
  expect(attachmentSrc({ mime: 'image/png', data: 'AQID' })).toBe('data:image/png;base64,AQID')
})

it('tells same content by digest, then key, then data', () => {
  expect(sameAttachmentFile({ key: 'a', digest: 'd' }, { key: 'b', digest: 'd' })).toBe(true)
  expect(sameAttachmentFile({ key: 'a' }, { key: 'a' })).toBe(true)
  expect(sameAttachmentFile({ key: 'a' }, { data: 'x' })).toBe(false)
  expect(sameAttachmentFile({ data: 'x' }, { data: 'x' })).toBe(true)
})
