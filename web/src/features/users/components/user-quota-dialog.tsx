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
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { getCurrencyDisplay, getCurrencyLabel } from '@/lib/currency'
import {
  formatQuota,
  parseQuotaFromDollars,
  quotaUnitsToDollars,
} from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import { cn } from '@/lib/utils'

import { adjustUserQuota } from '../api'
import type { ManageUserQuotaPayload, QuotaAdjustMode, User } from '../types'

interface UserQuotaDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  userId: number
  currentQuota: number
  creditUser?: Pick<
    User,
    'credit_limit' | 'credit_used' | 'quota' | 'wallet_reserved'
  >
  onSuccess: () => void
}

export function UserQuotaDialog(props: UserQuotaDialogProps) {
  const { t } = useTranslation()
  const [mode, setMode] = useState<QuotaAdjustMode | 'credit_grant' | 'prepay'>(
    'add'
  )
  const [amount, setAmount] = useState<string>()
  const [reference, setReference] = useState('')
  const [received, setReceived] = useState('')
  const [remark, setRemark] = useState('')
  const [loading, setLoading] = useState(false)

  const { meta: currencyMeta } = getCurrencyDisplay()
  const currencyLabel = getCurrencyLabel()
  const tokensOnly = currencyMeta.kind === 'tokens'

  const displayAmount =
    mode === 'prepay' &&
    currencyMeta.kind === 'currency' &&
    currencyMeta.currencyCode === 'CNY'
      ? (amount ?? received)
      : (amount ?? '')
  const amountValue = Number(displayAmount)
  const quotaValue = parseQuotaFromDollars(Math.abs(amountValue))
  const credit = props.creditUser
  const reserved = credit?.wallet_reserved ?? 0
  const minimumLimit =
    (credit?.credit_used ?? 0) + Math.max(0, reserved - (credit?.quota ?? 0))
  const creditLimit = parseQuotaFromDollars(amountValue)
  const invalidLimit =
    displayAmount === '' ||
    !Number.isFinite(amountValue) ||
    amountValue < 0 ||
    !Number.isSafeInteger(creditLimit) ||
    (amountValue > 0 && creditLimit === 0) ||
    (creditLimit === 0 && reserved > 0) ||
    (tokensOnly && !Number.isInteger(amountValue)) ||
    creditLimit < minimumLimit
  const cannotGrantCredit = !credit || invalidLimit || !reference.trim()
  // Store the actual RMB receipt in exact fen and the quota amount in the
  // wallet's configured unit, as in the fork's prepay form.
  const cashParts = /^(\d*)(?:\.(\d{1,2}))?$/.exec(received)
  const cashFen = cashParts
    ? Number(cashParts[1] + (cashParts[2] ?? '').padEnd(2, '0'))
    : 0
  const cannotPrepay =
    cashFen <= 0 ||
    !Number.isSafeInteger(cashFen) ||
    amountValue <= 0 ||
    (tokensOnly && !Number.isInteger(amountValue)) ||
    quotaValue <= 0 ||
    !Number.isSafeInteger(quotaValue) ||
    !reference.trim()

  const getPreviewText = () => {
    const current = props.currentQuota
    const val = quotaValue
    switch (mode) {
      case 'prepay':
        return credit?.credit_used && credit.credit_used > 0
          ? t(
              'This payment goes toward outstanding credit first ({{amount}}).',
              {
                amount: formatQuota(credit.credit_used),
              }
            )
          : `${t('Current quota')} ${formatQuota(current)}`
      case 'credit_grant':
        return `${t('Credit limit')}: ${formatQuota(credit?.credit_limit ?? 0)} · ${t('Outstanding credit')}: ${formatQuota(credit?.credit_used ?? 0)}`
      case 'add':
        return `${t('Current quota')}: ${formatQuota(current)}  +${formatQuota(val)} = ${formatQuota(current + val)}`
      case 'subtract':
        return `${t('Current quota')}: ${formatQuota(current)}  -${formatQuota(val)} = ${formatQuota(current - val)}`
      case 'override': {
        const overrideQuota = parseQuotaFromDollars(amountValue)
        return `${t('Current quota')}: ${formatQuota(current)} → ${formatQuota(overrideQuota)}`
      }
      default:
        return ''
    }
  }

  const resetFields = () => {
    setAmount(undefined)
    setReference('')
    setReceived('')
    setRemark('')
  }

  const handleConfirm = async () => {
    if (loading) return
    let payload: ManageUserQuotaPayload
    let successText = t('Quota adjusted successfully')
    if (mode === 'credit_grant') {
      if (cannotGrantCredit) return
      payload = {
        id: props.userId,
        action: mode,
        credit_limit: creditLimit,
        ref: reference.trim(),
      }
      successText = t('Credit limit updated')
    } else if (mode === 'prepay') {
      if (cannotPrepay) return
      payload = {
        id: props.userId,
        action: 'fund_op',
        op: 'prepay',
        value: quotaValue,
        cash_fen: cashFen,
        ref: reference.trim(),
        remark: remark.trim(),
      }
      successText = t('Offline payment recorded')
    } else {
      if ((!amount || quotaValue <= 0) && mode !== 'override') return
      payload = {
        id: props.userId,
        action: 'add_quota',
        mode,
        value:
          mode === 'override' ? parseQuotaFromDollars(amountValue) : quotaValue,
      }
    }

    setLoading(true)
    const failureText =
      mode === 'prepay'
        ? t('Failed to record offline payment')
        : t('Failed to adjust quota')
    try {
      const result = await adjustUserQuota(payload)
      if (result.success) {
        toast.success(successText)
        resetFields()
        setMode('add')
        props.onOpenChange(false)
        props.onSuccess()
      } else {
        handleServerError(result, failureText)
      }
    } catch (e: unknown) {
      handleServerError(e, failureText)
    } finally {
      setLoading(false)
    }
  }

  const handleCancel = () => {
    resetFields()
    setMode('add')
    props.onOpenChange(false)
  }

  const placeholder = tokensOnly
    ? t('Enter amount in tokens')
    : t('Enter amount in {{currency}}', { currency: currencyLabel })
  let amountLabel = t('Amount')
  if (mode === 'credit_grant') amountLabel = t('Credit limit')
  if (mode === 'prepay') amountLabel = t('Quota to credit')

  return (
    <Dialog
      open={props.open}
      onOpenChange={(open) => {
        if (!open && !loading) handleCancel()
      }}
      title={t('Adjust Quota')}
      description={t('Select an operation mode and enter the amount')}
      contentHeight='auto'
      bodyClassName='space-y-4'
      footer={
        <>
          <Button variant='outline' onClick={handleCancel}>
            {t('Cancel')}
          </Button>
          <Button
            onClick={handleConfirm}
            disabled={
              loading ||
              (mode === 'credit_grant' && cannotGrantCredit) ||
              (mode === 'prepay' && cannotPrepay)
            }
          >
            {loading ? t('Processing...') : t('Confirm')}
          </Button>
        </>
      }
    >
      <div className='space-y-4'>
        <div className='text-muted-foreground text-sm'>{getPreviewText()}</div>

        <div className='space-y-2'>
          <Label>{t('Mode')}</Label>
          <div className='flex flex-wrap gap-1'>
            {(
              ['add', 'subtract', 'override', 'credit_grant', 'prepay'] as const
            )
              .filter((m) => m !== 'credit_grant' || credit)
              .map((m) => (
                <Button
                  key={m}
                  type='button'
                  variant='outline'
                  size='sm'
                  className={cn(
                    mode === m &&
                      'bg-primary text-primary-foreground hover:bg-primary/90 hover:text-primary-foreground'
                  )}
                  onClick={() => {
                    setMode(m)
                    resetFields()
                    if (m === 'credit_grant') {
                      setAmount(
                        String(quotaUnitsToDollars(credit?.credit_limit ?? 0))
                      )
                    }
                  }}
                >
                  {m === 'add' && t('Add')}
                  {m === 'subtract' && t('Subtract')}
                  {m === 'override' && t('Override')}
                  {m === 'credit_grant' && t('Credit limit')}
                  {m === 'prepay' && t('Offline payment')}
                </Button>
              ))}
          </div>
        </div>

        {mode === 'prepay' && (
          <div className='space-y-2'>
            <Label htmlFor='offline-amount-received'>
              {t('Amount received (CNY)')}
            </Label>
            <Input
              id='offline-amount-received'
              type='number'
              min={0.01}
              step={0.01}
              value={received}
              onChange={(event) => setReceived(event.target.value)}
            />
          </div>
        )}
        <div className='space-y-2'>
          <Label htmlFor='quota-adjustment-amount'>
            {amountLabel} ({currencyLabel})
          </Label>
          <Input
            id='quota-adjustment-amount'
            type='number'
            step={tokensOnly ? 1 : 0.000001}
            min={mode === 'override' ? undefined : 0}
            placeholder={placeholder}
            value={displayAmount}
            onChange={(e) => setAmount(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') handleConfirm()
            }}
          />
          {mode === 'credit_grant' && creditLimit < minimumLimit && (
            <p className='text-destructive text-sm'>
              {t(
                'Credit limit must cover outstanding credit and any wallet overdraft'
              )}
            </p>
          )}
        </div>
        {mode === 'credit_grant' && (
          <div className='space-y-2'>
            <Label htmlFor='credit-agreement'>
              {t('Credit agreement reference')}
            </Label>
            <Input
              id='credit-agreement'
              required
              maxLength={255}
              value={reference}
              onChange={(event) => setReference(event.target.value)}
            />
          </div>
        )}
        {mode === 'prepay' && (
          <>
            <div className='space-y-2'>
              <Label htmlFor='offline-payment-reference'>
                {t('Payment reference')}
              </Label>
              <Input
                id='offline-payment-reference'
                required
                maxLength={255}
                value={reference}
                onChange={(event) => setReference(event.target.value)}
              />
            </div>
            <div className='space-y-2'>
              <Label htmlFor='offline-payment-remark'>{t('Remark')}</Label>
              <Textarea
                id='offline-payment-remark'
                rows={2}
                maxLength={255}
                placeholder={t('Optional')}
                value={remark}
                onChange={(event) => setRemark(event.target.value)}
              />
            </div>
          </>
        )}
      </div>
    </Dialog>
  )
}
