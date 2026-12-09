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
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { CustomerBillList } from '..'
import { getBill, listBills, type CustomerBillDetail } from '../api'
import { ViewCustomerBill } from '../view-bill'

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }),
}))
vi.mock('@/features/users/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/features/users/api')>()),
  getUser: vi.fn().mockResolvedValue({
    success: true,
    data: { id: 12, role: 1, username: 'sample' },
  }),
}))
vi.mock('../api', () => ({
  BILL_PAGE_SIZE: 10,
  downloadBill: vi.fn(),
  getBill: vi.fn(),
  listBills: vi.fn(),
}))

function renderBillingRoute(path: string) {
  const root = createRootRoute()
  const routeTree = root.addChildren([
    createRoute({
      getParentRoute: () => root,
      path: '/users/$userId/bills',
      component: () => <CustomerBillList userID={12} />,
    }),
    createRoute({
      getParentRoute: () => root,
      path: '/users/$userId/bills/$billId',
      component: () => <ViewCustomerBill userID={12} billID={1} />,
    }),
  ])
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  return { client, router }
}

describe('administrator customer bills', () => {
  beforeEach(() => vi.clearAllMocks())
  afterEach(() => vi.useRealTimers())

  it('guides users without credit to the automatic activation rule', async () => {
    vi.mocked(listBills).mockResolvedValue({
      items: [],
      total: 0,
      status: {
        started_at: 0,
        cny_per_quota: '1',
        credit_limit: 0,
        credit_used: 0,
        historical_outstanding_quota: 0,
        pending_repayment_quota: 0,
      },
    })
    renderBillingRoute('/users/12/bills')
    expect(
      await screen.findByText(
        'Set a positive credit limit to start customer billing.'
      )
    ).toBeInTheDocument()
    expect(
      screen.queryByRole('button', { name: 'Enable customer billing' })
    ).not.toBeInTheDocument()
  })

  it('shows the automatic bill, carried debt, and payment breakdown', async () => {
    const line = {
      model_name: 'sample-model',
      requests: 2,
      input_tokens: 10,
      output_tokens: 20,
      cache_read: 0,
      cache_write: 0,
      images: 0,
      seconds: 0,
      quota: 100,
      wallet_quota: 30,
      credit_quota: 70,
    }
    const issued: CustomerBillDetail = {
      id: 1,
      user_id: 12,
      username: 'sample',
      number: 'wanling-202603-1234abcd5678',
      start: 1769788800,
      end: 1772208000,
      due: Date.parse('2026-03-16T00:00:00+08:00') / 1000,
      issued_at: 1772208000,
      cny_per_quota: '1',
      payments_pending: false,
      historical_outstanding_quota: 0,
      historical_at_issue_quota: 0,
      earlier_at_issue_quota: 25,
      adjustment_quota: 0,
      adjustment_credit_quota: 0,
      credit_limit_at_issue: 100,
      credit_available_at_issue: 30,
      totals: line,
      lines: [line],
      carried_debt_quota: 10,
      original_due_quota: 65,
      outstanding_quota: 40,
      outstanding_cny: '40.01',
      due_at_issue_cny: '65.00',
      repaid_at_issue_quota: 15,
      repaid_at_issue_cny: '15.00',
      repaid_quota: 40,
      repaid_cny: '39.99',
      repaid_after_issue_cny: '24.99',
      payments: [
        {
          fund_entry_id: 1,
          created_at: 1700000000,
          source: 'admin_cash',
          quota: 25,
          applied_cny: '24.99',
        },
      ],
    }
    const billingStatus = {
      started_at: 1700000000,
      cny_per_quota: '1',
      credit_limit: 100,
      credit_used: 70,
      historical_outstanding_quota: 0,
      pending_repayment_quota: '40',
    }
    vi.mocked(listBills).mockResolvedValue({
      items: [issued],
      total: 1,
      status: billingStatus,
    })
    vi.mocked(getBill).mockResolvedValue(issued)
    const { client, router } = renderBillingRoute('/users/12/bills')
    const link = await screen.findByRole('link', { name: issued.number })
    expect(screen.getByText('2026-03-15')).toBeInTheDocument()
    expect(screen.getByText('¥110.000000')).toBeInTheDocument()
    expect(screen.getByText('¥40.01')).toBeInTheDocument()
    expect(screen.getByText(/Bills are issued on the 1st/)).toBeInTheDocument()
    expect(screen.queryByText(/Billing enabled on/)).not.toBeInTheDocument()
    expect(screen.queryByText(/Historical outstanding/)).not.toBeInTheDocument()
    expect(screen.queryByText('Generate bill')).not.toBeInTheDocument()
    expect(
      screen.getByText('Payments received, awaiting bill matching ¥40.00')
    ).toBeInTheDocument()
    await userEvent.click(link)
    expect(
      await screen.findByRole('button', { name: 'Download bill (PDF)' })
    ).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/users/12/bills/1')
    expect(screen.queryByLabelText('Start date')).not.toBeInTheDocument()
    expect(
      screen.getByText('Repaid to this bill').parentElement
    ).toHaveTextContent('¥39.99')
    expect(
      screen.queryByText('Wallet used', { selector: 'dt' })
    ).not.toBeInTheDocument()
    expect(screen.queryByText('Due at issue')).not.toBeInTheDocument()
    expect(screen.queryByText('Prior unbilled debt')).not.toBeInTheDocument()
    await userEvent.click(
      screen.getByRole('button', { name: 'Reconciliation details' })
    )
    expect(
      screen.queryByText('Earlier periods outstanding at issue')
    ).not.toBeInTheDocument()
    expect(screen.getByText('Due at issue').parentElement).toHaveTextContent(
      '¥65.00'
    )
    expect(
      screen.getByText('Wallet used', { selector: 'dt' }).parentElement
    ).toHaveTextContent('¥30.000000')
    expect(
      screen.queryByRole('columnheader', { name: 'Wallet used' })
    ).not.toBeInTheDocument()
    expect(
      screen.queryByRole('columnheader', { name: 'Credit used' })
    ).not.toBeInTheDocument()
    expect(
      screen.getByText('Credit used', { selector: 'dt' }).parentElement
    ).toHaveTextContent('¥70.000000')
    expect(screen.getByText('¥110.000000')).toBeInTheDocument()
    expect(
      screen.getByText('Prior unbilled debt').parentElement
    ).toHaveTextContent('¥10.00')
    expect(screen.queryByText('Repaid before issue')).not.toBeInTheDocument()
    expect(screen.queryByText('Repaid after issue')).not.toBeInTheDocument()
    expect(screen.getAllByText('Repaid to this bill')).toHaveLength(1)
    expect(screen.getByText('Offline payment').parentElement).toHaveTextContent(
      '¥24.99'
    )
    expect(
      screen.getByText('Outstanding on this bill').parentElement
    ).toHaveTextContent('¥40.01')
    expect(screen.queryByText('Bill paid in full')).not.toBeInTheDocument()

    const settled: CustomerBillDetail = {
      ...issued,
      outstanding_quota: 0,
      outstanding_cny: '0.00',
      repaid_quota: 80,
      repaid_cny: '80.00',
      repaid_after_issue_cny: '65.00',
      payments: [
        ...issued.payments,
        {
          fund_entry_id: 2,
          created_at: 1700000001,
          source: 'online_pay',
          quota: 40,
          applied_cny: '40.01',
        },
      ],
    }
    vi.mocked(getBill).mockResolvedValue(settled)
    await act(async () => {
      await client.invalidateQueries({
        queryKey: ['customer-bills', 12, 'bill', 1],
      })
    })
    expect(await screen.findByText('Bill paid in full')).toBeInTheDocument()
    expect(
      screen.getByText('Outstanding on this bill').parentElement
    ).toHaveTextContent('¥0.00')
    expect(screen.getByText('Online payment').parentElement).toHaveTextContent(
      '¥40.01'
    )

    const pending = { ...settled, payments_pending: true }
    vi.mocked(getBill).mockResolvedValue(pending)
    await act(async () => {
      await client.invalidateQueries({
        queryKey: ['customer-bills', 12, 'bill', 1],
      })
    })
    await waitFor(() => {
      expect(
        screen.getByText('Outstanding on this bill').parentElement
      ).toHaveTextContent('Payment matching pending')
    })
    expect(screen.queryByText('Bill paid in full')).not.toBeInTheDocument()
  })
})
