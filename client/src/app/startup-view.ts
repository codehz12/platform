/**
 * DOM builders for the pre-Shell startup surfaces (pairing, connection status,
 * blocked/error screens). Everything is created with createElement/textContent;
 * no server/pairing value is ever inserted as HTML. The pairing code is kept
 * only in a password input / in-memory callback argument.
 */

export const DEFAULT_DEVICE_NAME = 'Android tablet'

export interface PairingViewOptions {
  title: string
  description?: string
  /** Initial code (for the fragment-driven auto pairing flow). */
  initialCode?: string
  initialDeviceName?: string
  /** Initial error/notice shown under the form (code/message only). */
  initialError?: string
  onSubmit?: (code: string, deviceName: string) => void
}

export class PairingView {
  readonly element: HTMLElement
  private readonly codeInput: HTMLInputElement
  private readonly nameInput: HTMLInputElement
  private readonly submit: HTMLButtonElement
  private readonly errorBox: HTMLElement

  constructor(document: Document, options: PairingViewOptions) {
    const screen = document.createElement('div')
    screen.className = 'bootstrap-screen pairing-screen'
    screen.setAttribute('data-screen', 'pairing')

    const title = document.createElement('h1')
    title.className = 'bootstrap-title'
    title.textContent = options.title
    screen.append(title)

    if (options.description !== undefined) {
      const description = document.createElement('p')
      description.className = 'bootstrap-description'
      description.textContent = options.description
      screen.append(description)
    }

    const form = document.createElement('form')
    form.className = 'pairing-form'
    form.setAttribute('data-role', 'pairing-form')
    form.noValidate = true

    const codeLabel = document.createElement('label')
    codeLabel.className = 'field'
    codeLabel.textContent = '配对码'
    const codeInput = document.createElement('input')
    codeInput.name = 'pairingCode'
    codeInput.type = 'password'
    codeInput.autocomplete = 'off'
    codeInput.setAttribute('autocapitalize', 'off')
    codeInput.setAttribute('spellcheck', 'false')
    if (options.initialCode !== undefined) codeInput.value = options.initialCode
    codeLabel.append(codeInput)

    const nameLabel = document.createElement('label')
    nameLabel.className = 'field'
    nameLabel.textContent = '设备名称'
    const nameInput = document.createElement('input')
    nameInput.name = 'deviceName'
    nameInput.type = 'text'
    nameInput.autocomplete = 'off'
    nameInput.value = options.initialDeviceName ?? DEFAULT_DEVICE_NAME
    nameLabel.append(nameInput)

    const errorBox = document.createElement('p')
    errorBox.className = 'pairing-error bootstrap-error'
    errorBox.setAttribute('role', 'alert')
    errorBox.hidden = options.initialError === undefined
    errorBox.textContent = options.initialError ?? ''

    const submit = document.createElement('button')
    submit.type = 'submit'
    submit.className = 'primary'
    submit.textContent = '配对'

    form.append(codeLabel, nameLabel, errorBox, submit)
    form.addEventListener('submit', (event) => {
      event.preventDefault()
      const code = codeInput.value.trim()
      const deviceName = nameInput.value.trim()
      if (code.length === 0) {
        this.setError('请输入配对码')
        codeInput.focus()
        return
      }
      options.onSubmit?.(code, deviceName.length > 0 ? deviceName : DEFAULT_DEVICE_NAME)
    })
    screen.append(form)

    this.element = screen
    this.codeInput = codeInput
    this.nameInput = nameInput
    this.submit = submit
    this.errorBox = errorBox
  }

  get code(): string {
    return this.codeInput.value
  }

  setBusy(busy: boolean): void {
    this.submit.disabled = busy
    this.codeInput.disabled = busy
    this.nameInput.disabled = busy
  }

  setError(message: string | undefined): void {
    if (message === undefined || message.length === 0) {
      this.errorBox.hidden = true
      this.errorBox.textContent = ''
      return
    }
    this.errorBox.textContent = message
    this.errorBox.hidden = false
  }

  /** Drops the pairing code from the DOM once pairing has succeeded. */
  clearCode(): void {
    this.codeInput.value = ''
  }

  focusCode(): void {
    this.codeInput.focus()
  }
}

export interface StatusViewAction {
  label: string
  /** Stable data-action hook for tests and future keyboard wiring. */
  action: string
  onSelect: () => void
  secondary?: boolean
}

export interface StatusViewOptions {
  title: string
  message?: string
  actions?: readonly StatusViewAction[]
  /** 'status' for connecting/reconnecting, 'error' for blocked/failed. */
  tone?: 'status' | 'error'
}

/** A plain title/message/actions screen; all dynamic text is textContent. */
export function createStatusView(
  document: Document,
  options: StatusViewOptions,
): HTMLElement {
  const screen = document.createElement('div')
  screen.className = `bootstrap-screen status-screen ${options.tone === 'error' ? 'bootstrap-error-screen' : ''}`.trim()
  screen.setAttribute('data-screen', options.tone === 'error' ? 'error' : 'status')
  if (options.tone === 'error') {
    screen.setAttribute('role', 'alert')
  }

  const title = document.createElement('h1')
  title.className = 'bootstrap-title'
  title.textContent = options.title
  screen.append(title)

  if (options.message !== undefined) {
    const message = document.createElement('p')
    message.className = 'bootstrap-message'
    message.textContent = options.message
    screen.append(message)
  }

  if (options.actions && options.actions.length > 0) {
    const actions = document.createElement('div')
    actions.className = 'bootstrap-actions'
    for (const action of options.actions) {
      const button = document.createElement('button')
      button.type = 'button'
      button.className = action.secondary ? 'secondary' : 'primary'
      button.setAttribute('data-action', action.action)
      button.textContent = action.label
      button.addEventListener('click', () => {
        action.onSelect()
      })
      actions.append(button)
    }
    screen.append(actions)
  }

  return screen
}
