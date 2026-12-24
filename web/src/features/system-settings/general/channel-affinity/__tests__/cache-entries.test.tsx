import { render, screen, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { CacheEntriesDialog } from '../cache-entries-dialog'

it('shows the user and token for a session key and falls back to the hint for legacy entries', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        total: 3,
        entries: [
          {
            key: 'session:thread-a',
            username: 'example-user',
            user_id: 3,
            token_id: 126,
            token_name: 'development',
            channel_id: 34,
          },
          { key: 'session:thread-b', user_id: 7, channel_id: 41 },
          { key: 'session:thread-c', key_hint: 'old-hint', channel_id: 38 },
        ],
      },
    },
  })
  render(<CacheEntriesDialog open onOpenChange={vi.fn()} />)

  const session = await screen.findByRole('row', { name: /session:thread-a/ })
  const identity = within(session).getByRole('cell', { name: /example-user/ })
  expect(identity).toHaveTextContent('User #3')
  expect(identity).toHaveTextContent('Token #126')
  expect(identity).toHaveTextContent('development')
  const partial = screen.getByRole('row', { name: /session:thread-b/ })
  expect(partial).toHaveTextContent('User #7')
  expect(partial).not.toHaveTextContent('Token #')
  expect(
    screen.getByRole('row', { name: /session:thread-c/ })
  ).toHaveTextContent('old-hint')
})
