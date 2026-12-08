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
import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import {
  StaticDataTable,
  type StaticDataTableColumn,
} from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { SectionPageLayout } from '@/components/layout'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'

import { BILL_PAGE_SIZE, type CustomerBill } from './api'
import { BillBreadcrumb, PendingBillPayments } from './bill-page-parts'
import { billDate, formatBillCNY, formatBillPayment } from './format'
import {
  billListOptions,
  billingStatusOptions,
  useBillingCustomerName,
} from './queries'

export function CustomerBillList(props: { userID: number }) {
  const { t } = useTranslation()
  const { userID } = props
  const userId = String(userID)
  const customerName = useBillingCustomerName(userID)
  const [page, setPage] = useState(1)
  const status = useQuery(billingStatusOptions(userID))
  const billingActive = (status.data?.started_at ?? 0) > 0
  const bills = useQuery({
    ...billListOptions(userID, page),
    enabled: billingActive,
  })
  const totalPages = Math.max(
    1,
    Math.ceil((bills.data?.total ?? 0) / BILL_PAGE_SIZE)
  )
  const columns: StaticDataTableColumn<CustomerBill>[] = [
    {
      id: 'number',
      header: t('Bill number'),
      cell: (bill) => (
        <Link
          className='text-primary font-medium hover:underline'
          to='/users/$userId/bills/$billId'
          params={{ userId, billId: String(bill.id) }}
        >
          {bill.number}
        </Link>
      ),
    },
    {
      id: 'period',
      header: t('Billing period'),
      cell: (bill) => `${billDate(bill.start)} – ${billDate(bill.end - 1)}`,
    },
    {
      id: 'due',
      header: t('Due date'),
      cell: (bill) => billDate(bill.due - 1),
    },
    {
      id: 'consumption',
      header: t('Period consumption'),
      className: 'text-right',
      cellClassName: 'text-right tabular-nums',
      cell: (bill) => formatBillCNY(bill.totals.quota, bill.cny_per_quota, 6),
    },
    {
      id: 'outstanding',
      header: t('Outstanding on this bill'),
      className: 'text-right',
      cellClassName: 'text-right font-medium tabular-nums',
      cell: (bill) =>
        bill.payments_pending
          ? t('Payment matching pending')
          : formatBillPayment(bill.outstanding_cny),
    },
  ]

  return (
    <SectionPageLayout stackActionsOnMobile>
      <SectionPageLayout.Breadcrumb>
        <BillBreadcrumb current={customerName} />
      </SectionPageLayout.Breadcrumb>
      <SectionPageLayout.Title>{t('Customer bills')}</SectionPageLayout.Title>
      <SectionPageLayout.Actions>
        {billingActive && (
          <Button
            size='sm'
            render={<Link to='/users/$userId/bills/new' params={{ userId }} />}
          >
            <Plus />
            {t('Generate bill')}
          </Button>
        )}
      </SectionPageLayout.Actions>
      <SectionPageLayout.Content>
        <div className='space-y-4'>
          {status.isPending && <LoadingState />}
          {status.isError && (
            <ErrorState onRetry={() => void status.refetch()} />
          )}
          {status.data && !billingActive && (
            <EmptyState
              title={t(
                'Set a positive credit limit to start customer billing.'
              )}
              bordered
            />
          )}
          {status.data && billingActive && (
            <>
              <p className='text-muted-foreground text-sm'>
                {t('Billing enabled on')} {billDate(status.data.started_at)}
                {' · '}
                {t('Historical outstanding')}{' '}
                {formatBillCNY(
                  status.data.historical_outstanding_quota,
                  status.data.cny_per_quota
                )}
              </p>
              <PendingBillPayments status={status.data} />
            </>
          )}
          {billingActive && bills.isPending && <LoadingState />}
          {billingActive && bills.isError && (
            <ErrorState onRetry={() => void bills.refetch()} />
          )}
          {billingActive && bills.data?.items.length === 0 && (
            <EmptyState title={t('No bills issued yet')} bordered />
          )}
          {bills.data && bills.data.items.length > 0 && (
            <StaticDataTable
              columns={columns}
              data={bills.data.items}
              getRowKey={(bill) => bill.id}
              tableClassName='min-w-max'
            />
          )}
          {totalPages > 1 && (
            <div className='flex items-center justify-end gap-3'>
              <Button
                size='sm'
                variant='outline'
                disabled={page === 1}
                onClick={() => setPage(page - 1)}
              >
                {t('Previous')}
              </Button>
              <span className='text-muted-foreground text-sm tabular-nums'>
                {page} / {totalPages}
              </span>
              <Button
                size='sm'
                variant='outline'
                disabled={page >= totalPages}
                onClick={() => setPage(page + 1)}
              >
                {t('Next')}
              </Button>
            </div>
          )}
        </div>
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}
