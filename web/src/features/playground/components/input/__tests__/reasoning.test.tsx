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
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { DEFAULT_CONFIG, DEFAULT_PARAMETER_ENABLED } from '../../../constants'
import { buildChatCompletionPayload } from '../../../lib/streaming/payload-builder'
import { PlaygroundParameterPanel } from '../playground-parameter-panel'

afterEach(cleanup)

it('offers the returned levels and sends only an explicit choice', async () => {
  const onConfigChange = vi.fn()
  const user = userEvent.setup()
  render(
    <PlaygroundParameterPanel
      config={DEFAULT_CONFIG}
      efforts={['low', 'high']}
      onConfigChange={onConfigChange}
      onParameterEnabledChange={vi.fn()}
      parameterEnabled={DEFAULT_PARAMETER_ENABLED}
    />
  )
  await user.click(screen.getByRole('button', { name: 'Parameters' }))
  const select = await screen.findByLabelText('Reasoning Effort')
  await user.click(select)
  expect(await screen.findByText('low')).toBeVisible()
  expect(screen.queryByText('max')).not.toBeInTheDocument()
  await user.selectOptions(select, 'high')
  expect(onConfigChange).toHaveBeenCalledWith('reasoning_effort', 'high')
  expect(
    buildChatCompletionPayload([], DEFAULT_CONFIG, DEFAULT_PARAMETER_ENABLED)
  ).not.toHaveProperty('reasoning_effort')
  expect(
    buildChatCompletionPayload(
      [],
      { ...DEFAULT_CONFIG, reasoning_effort: 'high' },
      DEFAULT_PARAMETER_ENABLED
    ).reasoning_effort
  ).toBe('high')
})
