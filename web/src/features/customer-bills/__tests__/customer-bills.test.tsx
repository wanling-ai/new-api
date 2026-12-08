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
import {
  buildBill,
  getBill,
  getBillingStatus,
  listBills,
  type CustomerBill,
  type CustomerBillDetail,
} from '../api'
import { CreateCustomerBill } from '../create-bill'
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
  buildBill: vi.fn(),
  downloadBill: vi.fn(),
  getBill: vi.fn(),
  getBillingStatus: vi.fn(),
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
      path: '/users/$userId/bills/new',
      component: () => <CreateCustomerBill userID={12} />,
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
    vi.mocked(getBillingStatus).mockResolvedValue({
      started_at: 0,
      cny_per_quota: '1',
      credit_limit: 0,
      credit_used: 0,
      historical_outstanding_quota: 0,
      pending_repayment_quota: 0,
    })
    vi.mocked(listBills).mockResolvedValue({ items: [], total: 0 })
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

  function date(day: string) {
    return Date.parse(`${day}T00:00:00+08:00`) / 1000
  }

  function issuedBill(
    id: number,
    start: string,
    exclusiveEnd: string
  ): CustomerBill {
    return {
      id,
      user_id: 12,
      username: 'sample',
      number: `wanling-202612-${id}`,
      start: date(start),
      end: date(exclusiveEnd),
      due: date('2027-01-01'),
      issued_at: date(exclusiveEnd),
      cny_per_quota: '1',
      original_due_quota: '0',
      repaid_at_issue_quota: '0',
      historical_at_issue_quota: '0',
      earlier_at_issue_quota: '0',
      credit_limit_at_issue: '100',
      credit_available_at_issue: '100',
      outstanding_quota: '0',
      outstanding_cny: '0.00',
      payments_pending: false,
      totals: {
        model_name: 'sample-model',
        requests: 1,
        input_tokens: 1,
        output_tokens: 1,
        cache_read: 0,
        cache_write: 0,
        images: 0,
        seconds: 0,
        quota: '0',
        wallet_quota: '0',
        credit_quota: '0',
      },
    }
  }

  function setupPeriods(items: CustomerBill[]) {
    vi.setSystemTime(new Date('2026-12-21T12:00:00+08:00'))
    vi.mocked(getBillingStatus).mockResolvedValue({
      started_at: date('2026-12-01'),
      cny_per_quota: '1',
      credit_limit: 100,
      credit_used: 0,
      historical_outstanding_quota: 0,
      pending_repayment_quota: 0,
    })
    vi.mocked(listBills).mockResolvedValue({ items, total: items.length })
    renderBillingRoute('/users/12/bills/new')
  }

  it('defaults to the latest gap and limits an older manually selected range to its own gap', async () => {
    setupPeriods([
      issuedBill(2, '2026-12-12', '2026-12-16'),
      issuedBill(1, '2026-12-05', '2026-12-09'),
    ])
    const start = await screen.findByLabelText('Start date')
    const end = screen.getByLabelText('End date')
    expect(start).toHaveTextContent('2026-12-16')
    expect(end).toHaveTextContent('2026-12-20')

    await userEvent.click(start)
    expect(
      await screen.findByRole('button', { name: /December 12th/ })
    ).toBeDisabled()
    await userEvent.click(screen.getByRole('button', { name: /December 10th/ }))
    expect(screen.getByRole('button', { name: 'Preview bill' })).toBeDisabled()

    await userEvent.click(end)
    expect(
      await screen.findByRole('button', { name: /December 16th/ })
    ).toBeDisabled()
    await userEvent.click(screen.getByRole('button', { name: /December 11th/ }))
    expect(start).toHaveTextContent('2026-12-10')
    expect(end).toHaveTextContent('2026-12-11')
    expect(screen.getByRole('button', { name: 'Preview bill' })).toBeEnabled()
  })

  it('leaves dates empty and blocks preview when every completed date is already billed', async () => {
    setupPeriods([issuedBill(1, '2026-12-01', '2026-12-21')])
    await screen.findByText(/No completed unbilled dates/)
    expect(screen.getByLabelText('Start date')).not.toHaveTextContent(
      '2026-12-01'
    )
    expect(screen.getByRole('button', { name: 'Preview bill' })).toBeDisabled()
  })

  it('requires a preview before issuing and displays both the original due and the outstanding balance', async () => {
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
    const base: CustomerBillDetail = {
      id: 0,
      user_id: 12,
      username: 'sample',
      number: '',
      start: 1769788800,
      end: 1772208000,
      due: 1774800000,
      issued_at: 0,
      cny_per_quota: '1',
      original_due_quota: 70,
      outstanding_quota: 70,
      outstanding_cny: '70.00',
      due_at_issue_cny: '70.00',
      payments_pending: false,
      historical_outstanding_quota: 0,
      historical_at_issue_quota: 0,
      earlier_at_issue_quota: 0,
      repaid_at_issue_quota: 0,
      repaid_at_issue_cny: '0.00',
      repaid_quota: 0,
      repaid_cny: '0.00',
      repaid_after_issue_cny: '0.00',
      adjustment_quota: 0,
      adjustment_credit_quota: 0,
      credit_limit_at_issue: 100,
      credit_available_at_issue: 30,
      totals: line,
      lines: [line],
      payments: [],
      revision: 'reviewed-preview',
    }
    const issued: CustomerBillDetail = {
      ...base,
      id: 1,
      number: 'INV-SAMPLE',
      original_due_quota: 55,
      outstanding_quota: 30,
      outstanding_cny: '30.01',
      due_at_issue_cny: '55.00',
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
    vi.mocked(getBillingStatus).mockResolvedValue(billingStatus)
    vi.mocked(listBills).mockResolvedValue({ items: [], total: 0 })
    vi.mocked(buildBill)
      .mockResolvedValueOnce(base)
      .mockResolvedValueOnce(issued)
    vi.mocked(getBill).mockResolvedValue(issued)
    const { client, router } = renderBillingRoute('/users/12/bills')
    await screen.findByText('No bills issued yet')
    expect(screen.queryByLabelText('Start date')).not.toBeInTheDocument()
    await userEvent.click(
      await screen.findByText('Generate bill', { exact: true })
    )
    const previewButton = await screen.findByRole('button', {
      name: 'Preview bill',
    })
    expect(screen.queryByText('No bills issued yet')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Issue bill' })).toBeDisabled()
    await userEvent.click(previewButton)
    expect(await screen.findByText('sample-model')).toBeInTheDocument()
    const issueButton = screen.getByRole('button', { name: 'Issue bill' })
    expect(
      screen.getByText('Payments received, awaiting bill matching ¥40.00')
    ).toBeInTheDocument()
    expect(issueButton).toBeDisabled()
    vi.mocked(getBillingStatus).mockResolvedValue({
      ...billingStatus,
      pending_repayment_quota: '0',
    })
    await act(async () => {
      await client.invalidateQueries({
        queryKey: ['customer-bills', 12, 'status'],
      })
    })
    await waitFor(() => expect(issueButton).toBeEnabled())
    await userEvent.click(issueButton)
    await userEvent.click(
      await screen.findByRole('button', { name: 'Continue' })
    )
    expect(
      await screen.findByRole('button', { name: 'Download bill (PDF)' })
    ).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/users/12/bills/1')
    expect(screen.queryByLabelText('Start date')).not.toBeInTheDocument()
    expect(screen.getByText('Due at issue').parentElement).toHaveTextContent(
      '¥55.00'
    )
    expect(
      screen.getByText('Repaid before issue').parentElement
    ).toHaveTextContent('¥15.00')
    expect(
      screen.getByText('Repaid after issue').parentElement
    ).toHaveTextContent('¥24.99')
    expect(screen.getByText('Offline payment').parentElement).toHaveTextContent(
      '¥24.99'
    )
    expect(
      screen.getByText('Outstanding on this bill').parentElement
    ).toHaveTextContent('¥30.01')
    expect(vi.mocked(buildBill)).toHaveBeenLastCalledWith(
      12,
      expect.objectContaining({ start_date: expect.any(String) }),
      false,
      'reviewed-preview'
    )

    const pending = { ...issued, payments_pending: true }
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
  })
})
