import { Events } from '@wailsio/runtime'
import { chooseBrowserFiles } from './browserFilePicker'
import { t } from './i18n'
import { confirmAction, showToast } from '../states/ui'

// The web version's stand-ins for the native file dialogs (webtransfer.go).
// The server offers a file it saved for the browser to download, or asks the
// browser to pick files and upload them for a command that waits for them.

type DownloadOffer = { url: string; name: string }
type PickRequest = { url: string; title: string; accept: string; multiple: boolean }

export function installWebTransfer() {
  Events.On('web.download', (event) => downloadFile(event.data as DownloadOffer))
  Events.On('web.pickFiles', (event) => void pickFiles(event.data as PickRequest))
}

export function downloadFile(offer: DownloadOffer) {
  const link = document.createElement('a')
  link.href = offer.url
  link.download = offer.name
  link.style.display = 'none'
  document.body.appendChild(link)
  link.click()
  link.remove()
}

export async function pickFiles(request: PickRequest) {
  // Every open tab hears the request; the one in front answers it.
  if (!document.hasFocus()) return
  // Browsers show a file chooser only right after the user clicked something.
  // The click that started the command usually still counts; otherwise ask
  // for one more.
  const activation = (navigator as Navigator & { userActivation?: { isActive: boolean } }).userActivation
  if (activation && !activation.isActive) {
    const go = await confirmAction({
      title: request.title,
      message: t('web.chooseFileMessage'),
      confirmLabel: t('web.chooseFile'),
      cancelLabel: t('buttons.cancel'),
    })
    if (!go) return answer(request.url, null)
  }
  const files = await chooseBrowserFiles(request)
  await answer(request.url, files)
}

/** Uploads the chosen files, or tells the server the user cancelled. The
 *  browser streams each file from disk; nothing is read into the page. */
async function answer(url: string, files: File[] | null) {
  const form = new FormData()
  if (files) for (const file of files) form.append('file', file, file.name)
  else form.append('cancel', '')
  try {
    const response = await fetch(url, { method: 'POST', body: form })
    if (!response.ok) throw new Error(`${response.status} ${await response.text()}`)
  } catch (error) {
    console.error('File upload failed:', error)
    showToast(t('web.uploadFailed'), 'error')
  }
}
