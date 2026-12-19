/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { toast } from 'sonner'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { CCSwitchDialog } from '../cc-switch-dialog'

let queryClient: QueryClient

beforeEach(() => {
  queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: Infinity } },
  })
})

afterEach(() => {
  vi.restoreAllMocks()
  queryClient.clear()
})

function renderDialog(models = ['gpt-5.4', 'claude-sonnet-4-6']) {
  queryClient.setQueryData(['user-models-ccswitch'], {
    success: true,
    data: models,
  })
  const onOpenChange = vi.fn()
  render(
    <QueryClientProvider client={queryClient}>
      <CCSwitchDialog open onOpenChange={onOpenChange} tokenKey='test-only' />
    </QueryClientProvider>
  )
  return onOpenChange
}

describe('CC Switch model selection', () => {
  it.each(['Claude', 'Codex', 'Gemini'])(
    'opens %s models outside the clipping dialog and keeps the dialog open after selection',
    async (app) => {
      renderDialog()
      const user = userEvent.setup()
      await user.click(screen.getByRole('radio', { name: app }))
      const input = screen.getByRole('combobox', { name: 'Primary Model' })

      await user.click(input)

      expect(input).toHaveAttribute('aria-expanded', 'true')
      const list = await screen.findByRole('listbox')
      const dialog = screen.getByRole('dialog', { name: 'Import to CC Switch' })
      // The dialog is translated and clips overflow. Its popup must escape
      // that containing block to remain aligned and fully visible.
      expect(dialog).not.toContainElement(list)
      await user.click(screen.getByRole('option', { name: 'gpt-5.4' }))
      await waitFor(() => expect(input).toHaveValue('gpt-5.4'))
      expect(input).toHaveAttribute('aria-expanded', 'false')
      expect(dialog).toBeVisible()
    }
  )

  it('filters model names and supports keyboard selection and Escape without closing the dialog', async () => {
    renderDialog()
    const user = userEvent.setup()
    await user.click(screen.getByRole('radio', { name: 'Codex' }))
    const input = screen.getByRole('combobox', { name: 'Primary Model' })
    await user.click(input)
    await user.type(input, 'sonnet')

    expect(
      screen.queryByRole('option', { name: 'gpt-5.4' })
    ).not.toBeInTheDocument()
    expect(
      screen.getByRole('option', { name: 'claude-sonnet-4-6' })
    ).toBeVisible()
    await user.keyboard('{ArrowDown}{Enter}')
    await waitFor(() => expect(input).toHaveValue('claude-sonnet-4-6'))
    await user.click(input)
    await user.keyboard('{Escape}')

    expect(input).toHaveValue('claude-sonnet-4-6')
    expect(input).toHaveAttribute('aria-expanded', 'false')
    expect(screen.getByRole('dialog')).toBeVisible()
  })

  it('shows an empty result when no models are available and updates an open dropdown when models arrive', async () => {
    renderDialog([])
    const user = userEvent.setup()
    await user.click(screen.getByRole('radio', { name: 'Codex' }))
    const input = screen.getByRole('combobox', { name: 'Primary Model' })
    await user.click(screen.getByRole('button', { name: 'Primary Model' }))

    expect(await screen.findByText('No models found')).toBeVisible()
    await act(async () => {
      queryClient.setQueryData(['user-models-ccswitch'], {
        success: true,
        data: ['gpt-5.4'],
      })
    })
    await user.click(await screen.findByRole('option', { name: 'gpt-5.4' }))
    await waitFor(() => expect(input).toHaveValue('gpt-5.4'))
  })

  it('lets users edit the provider name without opening a model dropdown', async () => {
    renderDialog()
    const user = userEvent.setup()
    const input = screen.getByRole('textbox', { name: 'Name' })

    await user.clear(input)
    await user.type(input, 'Development')

    expect(input).toHaveValue('Development')
    expect(screen.queryByRole('listbox')).not.toBeInTheDocument()
  })
})

describe('CC Switch import link', () => {
  it('keeps the copy action between cancel and open when the footer stacks or wraps', () => {
    renderDialog()
    const actions = screen.getAllByRole('button', {
      name: /^(Cancel|Copy Link|Open CC Switch)$/,
    })
    expect(actions.map((button) => button.textContent)).toEqual([
      'Cancel',
      'Copy Link',
      'Open CC Switch',
    ])
    expect(actions[1].closest('[data-slot="dialog-footer"]')).toHaveClass(
      'flex-col',
      'sm:flex-row',
      'sm:flex-wrap'
    )
  })

  it.each(['Claude', 'Codex', 'Gemini'])(
    'copies the current %s configuration without opening or closing anything',
    async (app) => {
      const onOpenChange = renderDialog()
      const user = userEvent.setup()
      const open = vi.spyOn(window, 'open').mockReturnValue(null)
      await user.click(screen.getByRole('radio', { name: app }))
      await user.click(screen.getByRole('combobox', { name: 'Primary Model' }))
      await user.click(await screen.findByRole('option', { name: 'gpt-5.4' }))
      const copy = screen.getByRole('button', { name: 'Copy Link' })
      await user.click(copy)
      expect(
        await screen.findByRole('button', { name: 'Copied' })
      ).toBeVisible()
      const first = new URL(await navigator.clipboard.readText())
      expect(first.protocol).toBe('ccswitch:')
      expect(first.host).toBe('v1')
      expect(first.pathname).toBe('/import')
      expect(first.searchParams.get('app')).toBe(app.toLowerCase())
      expect(first.searchParams.get('apiKey')).toBe('sk-test-only')
      expect(first.searchParams.get('model')).toBe('gpt-5.4')
      expect(first.searchParams.get('endpoint')).toBe(
        window.location.origin + (app === 'Codex' ? '/v1' : '')
      )
      const name = screen.getByRole('textbox', { name: 'Name' })
      await user.clear(name)
      await user.type(name, 'Dev & Test')
      expect(copy).toHaveAccessibleName('Copy Link')
      await user.click(copy)
      const link = await navigator.clipboard.readText()
      expect(new URL(link).searchParams.get('name')).toBe('Dev & Test')
      expect(open).not.toHaveBeenCalled()
      expect(onOpenChange).not.toHaveBeenCalled()
      await user.click(screen.getByRole('button', { name: 'Open CC Switch' }))
      expect(open).toHaveBeenCalledWith(link, '_blank')
      expect(onOpenChange).toHaveBeenCalledWith(false)
    }
  )

  it('keeps the clipboard unchanged when the primary model is missing', async () => {
    renderDialog()
    const user = userEvent.setup()
    const warning = vi.spyOn(toast, 'warning')
    await navigator.clipboard.writeText('previous')
    await user.click(screen.getByRole('button', { name: 'Copy Link' }))
    expect(warning).toHaveBeenCalledWith('Please select a primary model')
    expect(await navigator.clipboard.readText()).toBe('previous')
  })

  it('reports clipboard failure without launching CC Switch', async () => {
    const onOpenChange = renderDialog()
    const user = userEvent.setup()
    const open = vi.spyOn(window, 'open').mockReturnValue(null)
    const error = vi.spyOn(toast, 'error')
    vi.spyOn(navigator.clipboard, 'writeText').mockRejectedValue(
      new Error('denied')
    )
    await user.click(screen.getByRole('combobox', { name: 'Primary Model' }))
    await user.click(await screen.findByRole('option', { name: 'gpt-5.4' }))
    await user.click(screen.getByRole('button', { name: 'Copy Link' }))
    await waitFor(() =>
      expect(error).toHaveBeenCalledWith(
        'Copy failed. Check your browser clipboard permissions.'
      )
    )
    expect(open).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()
  })
})
