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
import { createInstance } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import { expect, it } from 'vitest'

import { formatQuota } from '@/lib/format'

import { WalletStatsCard } from '../components/wallet-stats-card'
import type { UserWalletData } from '../types'

const i18n = createInstance()
await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })
const prepaid: UserWalletData = {
  id: 1,
  username: 'company',
  quota: 500000,
  used_quota: 0,
  request_count: 0,
  aff_count: 0,
  aff_quota: 0,
  aff_history_quota: 0,
  group: 'default',
}

it('subtracts a negative wallet from unused credit and shows historical repayments separately', () => {
  const user = {
    ...prepaid,
    credit_limit: 5000000,
    credit_used: 2000000,
    quota: -1000000,
    credit_settled: 750000,
  }
  render(
    <I18nextProvider i18n={i18n}>
      <WalletStatsCard user={user} />
    </I18nextProvider>
  )
  expect(
    screen.getByText('Available Balance').parentElement?.parentElement
  ).toHaveTextContent(formatQuota(2000000))
  expect(screen.getByText('Wallet balance').closest('dl')).toHaveClass(
    'grid-cols-2',
    'sm:grid-cols-4'
  )
  for (const [label, value] of [
    ['Wallet balance', -1000000],
    ['Credit limit', 5000000],
    ['Outstanding credit', 2000000],
    ['Total credit repaid', 750000],
  ] as const) {
    expect(screen.getByText(label).nextElementSibling).toHaveTextContent(
      formatQuota(value)
    )
  }
})

it('shows the shortfall when final usage exceeds the wallet and the full credit limit', () => {
  render(
    <I18nextProvider i18n={i18n}>
      <WalletStatsCard
        user={{
          ...prepaid,
          quota: -500000,
          credit_limit: 1000000,
          credit_used: 1000000,
        }}
      />
    </I18nextProvider>
  )
  expect(
    screen.getByText('Available Balance').parentElement?.parentElement
  ).toHaveTextContent(formatQuota(-500000))
  expect(
    screen.getByText('Wallet balance').nextElementSibling
  ).toHaveTextContent(formatQuota(-500000))
  expect(
    screen.getByText('Outstanding credit').nextElementSibling
  ).toHaveTextContent(formatQuota(1000000))
})

it('keeps current balance as the primary amount for a prepaid user', () => {
  render(
    <I18nextProvider i18n={i18n}>
      <WalletStatsCard user={prepaid} />
    </I18nextProvider>
  )
  expect(screen.getByText('Current Balance')).toBeVisible()
  expect(screen.queryByText('Credit limit')).not.toBeInTheDocument()
})

it('subtracts reservations from spendable funds while keeping cash and debt separate', () => {
  render(
    <I18nextProvider i18n={i18n}>
      <WalletStatsCard
        user={{
          ...prepaid,
          credit_limit: 1000000,
          credit_used: 250000,
          wallet_reserved: 300000,
        }}
      />
    </I18nextProvider>
  )
  expect(
    screen.getByText('Available Balance').parentElement?.parentElement
  ).toHaveTextContent(formatQuota(950000))
  expect(
    screen.getByText('Wallet balance').nextElementSibling
  ).toHaveTextContent(formatQuota(500000))
  expect(
    screen.getByText('Outstanding credit').nextElementSibling
  ).toHaveTextContent(formatQuota(250000))
})
