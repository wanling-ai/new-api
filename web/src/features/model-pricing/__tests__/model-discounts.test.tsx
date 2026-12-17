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
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'

import { ModelDiscountEditor, type ModelDiscounts } from '../model-discounts'

const name = 'doubao-seedance-2-0'
const entry = {
  model_name: name,
  usage_schema: {
    resolution: { enum: ['720p', '1080p'], description: 'Resolution' },
    video_input: { enum: ['none', 'video'] },
    tokens: { type: 'number', unit: 'token' },
  },
  effective: {
    'billing_setting.billing_expr':
      'u("resolution") == "720p" && u("video_input") == "none" ? tier("a", u("tokens") * 46 / 1000000) : u("resolution") == "720p" && u("video_input") == "video" ? tier("b", u("tokens") * 28 / 1000000) : u("resolution") == "1080p" && u("video_input") == "none" ? tier("c", u("tokens") * 51 / 1000000) : tier("d", u("tokens") * 31 / 1000000)',
  },
}

async function openEditor(
  rules: ModelDiscounts = {},
  group?: string,
  channel = false
) {
  const client = new QueryClient({
    defaultOptions: { queries: { staleTime: Infinity, gcTime: Infinity } },
  })
  if (channel) {
    client.setQueryData(['pricing'], {
      success: true,
      vendors: [],
      data: [
        {
          model_name: name,
          billing_mode: 'tiered_expr',
          billing_usage_schema: entry.usage_schema,
          billing_expr: entry.effective['billing_setting.billing_expr'],
        },
      ],
    })
  } else {
    client.setQueryData(['model-pricing-config'], {
      entries: [entry, { ...entry, model_name: 'outside' }],
    })
  }
  if (group) {
    client.setQueryData(['model-pricing-config', { group }], {
      entries: [entry],
    })
  }
  const onChange = vi.fn()
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <ModelDiscountEditor
        models={channel ? [name] : undefined}
        group={group}
        title='Model discounts'
        scope='A → video'
        rules={rules}
        onChange={onChange}
      />
    </QueryClientProvider>
  )
  await user.click(screen.getByRole('button', { name: /Model discounts/ }))
  return { user, onChange }
}

it('groups four task tiers by resolution without copying prices or conditions', async () => {
  const { user, onChange } = await openEditor()
  const selector = screen.getByRole('combobox', { name: 'Select model' })
  await user.click(selector)
  await user.type(selector, 'seedance')
  expect(screen.queryByRole('spinbutton')).not.toBeInTheDocument()
  await user.click(await screen.findByRole('option', { name }))
  await user.click(screen.getByRole('combobox', { name: 'Discount' }))
  await user.click(await screen.findByRole('option', { name: 'Resolution' }))
  await user.type(screen.getByLabelText('720p'), '60')
  await user.type(screen.getByLabelText('1080p'), '50')
  await user.click(screen.getByRole('button', { name: 'Apply' }))
  expect(onChange).toHaveBeenCalledWith({
    [name]: { dimension: 'resolution', values: { '720p': 0.6, '1080p': 0.5 } },
  })
})

it('rejects out-of-range purchase rates and saves one uniform percentage', async () => {
  const { user, onChange } = await openEditor({ [name]: { ratio: 0.8 } })
  const ratio = screen.getByLabelText('Model default')
  expect(ratio).toHaveValue(80)
  fireEvent.change(ratio, { target: { value: '101' } })
  expect(screen.getByRole('button', { name: 'Apply' })).toBeDisabled()
  fireEvent.change(ratio, { target: { value: '52' } })
  await user.click(screen.getByRole('button', { name: 'Apply' }))
  expect(onChange).toHaveBeenCalledWith({ [name]: { ratio: 0.52 } })
})

it('preserves stale tier references until explicitly removed and cancels edits', async () => {
  const { user, onChange } = await openEditor({
    [name]: { values: { old: 0.8 } },
  })
  expect(screen.getByRole('alert')).toBeVisible()
  expect(screen.getByLabelText('old')).toHaveValue(80)
  await user.click(screen.getByRole('button', { name: `Remove ${name}` }))
  await user.keyboard('{Escape}')
  await waitFor(() =>
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  )
  expect(onChange).not.toHaveBeenCalled()
})

it('limits new selections to the billing group and preserves inactive saved models', async () => {
  const { user } = await openEditor({ retired: { ratio: 0.8 } }, 'video')
  expect(screen.getByLabelText('Model default')).toHaveValue(80)
  await user.click(screen.getByRole('combobox', { name: 'Select model' }))
  expect(await screen.findByRole('option', { name })).toBeVisible()
  expect(
    screen.queryByRole('option', { name: 'outside' })
  ).not.toBeInTheDocument()
})

it('offers public pricing conditions to channel operators without access to pricing settings', async () => {
  const { user } = await openEditor(
    { [name]: { ratio: 0.52 } },
    undefined,
    true
  )
  await user.click(screen.getByRole('combobox', { name: 'Discount' }))
  expect(
    await screen.findByRole('option', { name: 'Resolution' })
  ).toBeVisible()
})
