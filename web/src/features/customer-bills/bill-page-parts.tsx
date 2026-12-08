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
import { Link } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'

import { Alert, AlertDescription } from '@/components/ui/alert'
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from '@/components/ui/breadcrumb'

import type { BillingStatus } from './api'
import { formatBillCNY } from './format'

export function BillBreadcrumb(props: { current: string; userID?: number }) {
  const { t } = useTranslation()
  return (
    <Breadcrumb>
      <BreadcrumbList>
        <BreadcrumbItem>
          <BreadcrumbLink render={<Link to='/users' />}>
            {t('Users')}
          </BreadcrumbLink>
        </BreadcrumbItem>
        <BreadcrumbSeparator />
        {props.userID !== undefined && (
          <>
            <BreadcrumbItem>
              <BreadcrumbLink
                render={
                  <Link
                    to='/users/$userId/bills'
                    params={{ userId: String(props.userID) }}
                  />
                }
              >
                {t('Customer bills')}
              </BreadcrumbLink>
            </BreadcrumbItem>
            <BreadcrumbSeparator />
          </>
        )}
        <BreadcrumbItem>
          <BreadcrumbPage>{props.current}</BreadcrumbPage>
        </BreadcrumbItem>
      </BreadcrumbList>
    </Breadcrumb>
  )
}

export function PendingBillPayments(props: { status: BillingStatus }) {
  const { t } = useTranslation()
  const status = props.status
  const hasUnallocatedPayment = BigInt(status.pending_repayment_quota ?? 0) > 0n
  if (!status.payments_pending && !hasUnallocatedPayment) return null
  return (
    <Alert>
      <AlertDescription>
        {hasUnallocatedPayment
          ? `${t('Payments received, awaiting bill matching')} ${formatBillCNY(status.pending_repayment_quota, status.cny_per_quota)}`
          : t('Payment matching pending')}
      </AlertDescription>
    </Alert>
  )
}
