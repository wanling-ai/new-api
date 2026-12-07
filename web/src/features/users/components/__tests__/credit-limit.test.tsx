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
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createInstance } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import { expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { quotaUnitsToDollars } from '@/lib/format'
import { useSystemConfigStore } from '@/stores/system-config-store'

import { UserQuotaDialog } from '../user-quota-dialog'

const i18n = createInstance()
await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

it('sets the absolute credit limit when the agreement is present and the limit covers outstanding credit and the wallet overdraft', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const events = userEvent.setup()
  render(
    <I18nextProvider i18n={i18n}>
      <UserQuotaDialog
        open
        userId={31}
        currentQuota={-500000}
        creditUser={{
          credit_limit: 5000000,
          credit_used: 1000000,
          quota: -500000,
        }}
        onOpenChange={vi.fn()}
        onSuccess={vi.fn()}
      />
    </I18nextProvider>
  )
  await events.click(screen.getByRole('button', { name: 'Credit limit' }))
  const amount = screen.getByRole('spinbutton', { name: /Credit limit/ })
  const submit = screen.getByRole('button', { name: 'Confirm' })
  expect(amount).toHaveValue(quotaUnitsToDollars(5000000))
  expect(submit).toBeDisabled()
  await events.clear(amount)
  await events.type(amount, String(quotaUnitsToDollars(1000000)))
  await events.type(
    screen.getByRole('textbox', { name: 'Credit agreement reference' }),
    ' CR-12 '
  )
  expect(submit).toBeDisabled()
  await events.clear(amount)
  await events.type(amount, String(quotaUnitsToDollars(1500000)))
  await events.click(submit)
  expect(post).toHaveBeenCalledWith('/api/user/manage', {
    id: 31,
    action: 'credit_grant',
    credit_limit: 1500000,
    ref: 'CR-12',
  })
})

it('posts an offline cash receipt with a separate wallet credit amount', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const events = userEvent.setup()
  render(
    <I18nextProvider i18n={i18n}>
      <UserQuotaDialog
        open
        userId={31}
        currentQuota={0}
        creditUser={{ credit_limit: 5000000, credit_used: 1000000, quota: 0 }}
        onOpenChange={vi.fn()}
        onSuccess={vi.fn()}
      />
    </I18nextProvider>
  )
  await events.click(screen.getByRole('button', { name: 'Offline payment' }))
  const submit = screen.getByRole('button', { name: 'Confirm' })
  expect(submit).toBeDisabled()
  await events.type(
    screen.getByRole('spinbutton', { name: /Amount received/ }),
    '5.05'
  )
  await events.type(
    screen.getByRole('textbox', { name: 'Payment reference' }),
    ' PAY-123 '
  )
  expect(submit).toBeDisabled()
  await events.type(
    screen.getByRole('spinbutton', { name: /Quota to credit/ }),
    String(quotaUnitsToDollars(5000000))
  )
  await events.click(submit)
  expect(post).toHaveBeenCalledWith('/api/user/manage', {
    id: 31,
    action: 'fund_op',
    op: 'prepay',
    value: 5000000,
    cash_fen: 505,
    ref: 'PAY-123',
    remark: '',
  })
})

it('keeps a cleared CNY credit amount empty until the operator replaces it', async () => {
  const { config, setConfig } = useSystemConfigStore.getState()
  setConfig({
    currency: {
      ...config.currency,
      quotaDisplayType: 'CNY',
      quotaPerUnit: 500000,
      usdExchangeRate: 7,
    },
  })
  try {
    const post = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true } })
    const events = userEvent.setup()
    render(
      <I18nextProvider i18n={i18n}>
        <UserQuotaDialog
          open
          userId={31}
          currentQuota={0}
          onOpenChange={vi.fn()}
          onSuccess={vi.fn()}
        />
      </I18nextProvider>
    )
    await events.click(screen.getByRole('button', { name: 'Offline payment' }))
    const amount = screen.getByRole('spinbutton', { name: /Quota to credit/ })
    await events.type(
      screen.getByRole('spinbutton', { name: /Amount received/ }),
      '70'
    )
    await events.type(
      screen.getByRole('textbox', { name: 'Payment reference' }),
      'PAY-CNY'
    )
    expect(amount).toHaveValue(70)
    const submit = screen.getByRole('button', { name: 'Confirm' })
    expect(submit).toBeEnabled()
    await events.clear(amount)
    expect(amount).toHaveValue(null)
    expect(submit).toBeDisabled()
    await events.type(amount, '10')
    expect(amount).toHaveValue(10)
    await events.click(submit)
    expect(post).toHaveBeenCalledWith(
      '/api/user/manage',
      expect.objectContaining({
        action: 'fund_op',
        op: 'prepay',
        value: 714286,
        cash_fen: 7000,
        ref: 'PAY-CNY',
      })
    )
  } finally {
    setConfig({ currency: config.currency })
  }
})

it('requires an explicit quota amount for custom currencies named CNY', async () => {
  const { config, setConfig } = useSystemConfigStore.getState()
  setConfig({
    currency: {
      ...config.currency,
      quotaDisplayType: 'CUSTOM',
      customCurrencySymbol: 'CNY',
      customCurrencyExchangeRate: 2,
    },
  })
  try {
    const events = userEvent.setup()
    render(
      <I18nextProvider i18n={i18n}>
        <UserQuotaDialog
          open
          userId={31}
          currentQuota={0}
          onOpenChange={vi.fn()}
          onSuccess={vi.fn()}
        />
      </I18nextProvider>
    )
    await events.click(screen.getByRole('button', { name: 'Offline payment' }))
    await events.type(
      screen.getByRole('spinbutton', { name: /Amount received/ }),
      '70'
    )
    await events.type(
      screen.getByRole('textbox', { name: 'Payment reference' }),
      'PAY-CUSTOM'
    )
    expect(
      screen.getByRole('spinbutton', { name: /Quota to credit/ })
    ).toHaveValue(null)
    expect(screen.getByRole('button', { name: 'Confirm' })).toBeDisabled()
  } finally {
    setConfig({ currency: config.currency })
  }
})
