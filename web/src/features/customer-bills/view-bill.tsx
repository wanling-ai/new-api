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
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { SectionPageLayout } from '@/components/layout'
import { LoadingState } from '@/components/loading-state'

import { BillDetail } from './bill-detail'
import { BillBreadcrumb } from './bill-page-parts'
import { billDetailOptions } from './queries'

export function ViewCustomerBill(props: { userID: number; billID: number }) {
  const { t } = useTranslation()
  const bill = useQuery(billDetailOptions(props.userID, props.billID))
  return (
    <SectionPageLayout>
      <SectionPageLayout.Breadcrumb>
        <BillBreadcrumb
          userID={props.userID}
          current={bill.data?.number ?? t('Bill details')}
        />
      </SectionPageLayout.Breadcrumb>
      <SectionPageLayout.Title>{t('Bill details')}</SectionPageLayout.Title>
      <SectionPageLayout.Content>
        {bill.isPending && <LoadingState />}
        {bill.isError && <ErrorState onRetry={() => void bill.refetch()} />}
        {bill.data && <BillDetail bill={bill.data} />}
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}
