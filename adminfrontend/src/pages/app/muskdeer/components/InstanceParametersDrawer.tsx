import { useState } from 'react';
import { Alert, Button, Descriptions, Divider, Drawer, Form, Input, InputNumber, Space, Tooltip } from 'antd';
import type { Rule } from 'antd/es/form';
import { useTranslation } from 'react-i18next';
import type { MuskdeerDepthParameters, MuskdeerInstance } from '@/api/generated/admin/v1';

function ParameterSection<T extends object>({
  title,
  values,
  labels,
}: {
  title: string;
  values?: T;
  labels: Record<keyof T, string>;
}) {
  const { t } = useTranslation('muskdeer');
  return <>
    <Divider>{t(title)}</Divider>
    <Descriptions bordered column={1} size="small" items={Object.keys(labels).map((name) => {
      const key = name as keyof T;
      const value = values?.[key];
      return {
        key: name,
        label: t(labels[key]),
        children: <span style={{ overflowWrap: 'anywhere' }}>{value === null || value === undefined ? '—'
          : typeof value === 'boolean' ? t(value ? 'yes' : 'no') : String(value)}</span>,
      };
    })} />
  </>;
}

// Positive decimal no greater than one with at most 18 fractional digits, as the maker validator accepts.
const makerFraction = /^(0\.(?=\d*[1-9])\d{1,18}|1(\.0{1,18})?)$/;
const makerFields = ['depth', 'quantityFraction', 'replacementFraction', 'bridgeSlots'] as const;

// The four maker parameters are edited in place: the backend keeps the revision and running processes read them live.
function MakerParametersForm({ current, saving, onSubmit }: {
  current: MuskdeerInstance;
  saving: boolean;
  onSubmit: (marketMaker: MuskdeerDepthParameters) => void;
}) {
  const { t } = useTranslation('muskdeer');
  const [form] = Form.useForm<MuskdeerDepthParameters>();
  const stored = current.parameters?.marketMaker ?? {};
  const watched = Form.useWatch([], form);
  const dirty = makerFields.some((name) => watched?.[name] !== undefined && String(watched[name]) !== String(stored[name] ?? ''));
  const required: Rule = { required: true, message: t('required') };
  const fraction: Rule[] = [required, { pattern: makerFraction, message: t('makerFractionRange') }];
  return <>
    <Divider>{t('market_maker')}</Divider>
    <Form<MuskdeerDepthParameters> form={form} name="makerParameters" layout="horizontal" labelCol={{ span: 8 }} wrapperCol={{ span: 16 }}
      initialValues={stored} disabled={saving}
      onFinish={(values) => onSubmit({
        depth: values.depth,
        quantityFraction: String(values.quantityFraction).trim(),
        replacementFraction: String(values.replacementFraction).trim(),
        bridgeSlots: values.bridgeSlots,
      })}>
      <Form.Item name="depth" label={t('depth')} rules={[required]}>
        <InputNumber min={1} max={20} precision={0} style={{ width: '100%' }} />
      </Form.Item>
      <Form.Item name="quantityFraction" label={t('makerQuantityFraction')} rules={fraction}><Input /></Form.Item>
      <Form.Item name="replacementFraction" label={t('replacementFraction')} rules={fraction}><Input /></Form.Item>
      <Form.Item name="bridgeSlots" label={t('bridgeSlots')} dependencies={['depth']} rules={[required, ({ getFieldValue }) => ({
        validator: (_, value?: number) => value === undefined || value === null || value <= Number(getFieldValue('depth'))
          ? Promise.resolve() : Promise.reject(new Error(t('makerBridgeSlotsRange'))),
      })]}>
        <InputNumber min={0} max={20} precision={0} style={{ width: '100%' }} />
      </Form.Item>
      <Form.Item wrapperCol={{ offset: 8, span: 16 }}>
        <Button type="primary" htmlType="submit" loading={saving} disabled={!dirty}>{t('save')}</Button>
      </Form.Item>
    </Form>
  </>;
}

export default function InstanceParametersDrawer({ current, onClose, onEdit, onSaveMaker, editLoading = false }: {
  current: MuskdeerInstance;
  onClose: () => void;
  onEdit?: () => void | Promise<void>;
  onSaveMaker?: (marketMaker: MuskdeerDepthParameters) => Promise<void>;
  editLoading?: boolean;
}) {
  const { t } = useTranslation('muskdeer');
  const [saving, setSaving] = useState(false);
  const parameters = current.parameters;
  const makerEditable = !!onSaveMaker && current.strategyType === 'market_maker' && !!parameters?.marketMaker;
  // A running maker changes only its maker parameters (inline below); other edits need a stopped instance.
  const locked = !!current.desiredRunning && current.strategyType !== 'market_maker';
  const fullEdit = onEdit && !(makerEditable && current.desiredRunning);
  const submit = async (marketMaker: MuskdeerDepthParameters) => {
    if (!onSaveMaker || saving) return;
    setSaving(true);
    try {
      await onSaveMaker(marketMaker);
    } finally {
      setSaving(false);
    }
  };
  return <Drawer open title={`${t('instanceDetails')} · ${current.instanceKey ?? current.symbol ?? ''}`}
    size={720} destroyOnHidden onClose={onClose}
    footer={<Space>
      <Button onClick={onClose}>{t('close')}</Button>
      {fullEdit && <Tooltip title={locked ? t('stopBeforeEdit') : undefined}>
        <span><Button type={makerEditable ? 'default' : 'primary'} disabled={locked || saving} loading={editLoading} onClick={onEdit}>{t(makerEditable ? 'editAll' : 'edit')}</Button></span>
      </Tooltip>}
    </Space>}>
    <Alert type="info" title={t(makerEditable ? 'makerInlineEditNotice' : 'readOnlyParametersNotice')} />
    <Alert type="info" title={t('accountLeverageNotice')} style={{ marginTop: 12 }} />
    <Divider>{t('identity')}</Divider>
    <Descriptions bordered column={1} size="small" items={[
      { key: 'instanceKey', label: t('instanceKey'), children: current.instanceKey },
      { key: 'strategyType', label: t('strategyType'), children: t(current.strategyType ?? '') },
      { key: 'implementation', label: t('implementation'), children: current.implementation },
      { key: 'symbol', label: t('symbol'), children: current.symbol },
      { key: 'accountId', label: t('accountId'), children: current.accountId },
      { key: 'accountLeverage', label: t('accountLeverage'), children: current.accountLeverage },
      { key: 'templateId', label: t('templateId'), children: current.templateId },
      { key: 'templateRevision', label: t('templateRevision'), children: current.templateRevision },
      { key: 'marketDataSource', label: t('marketDataSource'), children: current.marketDataSource },
      { key: 'revision', label: t('revision'), children: current.revision },
      { key: 'controlVersion', label: t('controlVersion'), children: current.controlVersion },
      { key: 'desiredRunning', label: t('desiredRunning'), children: t(current.desiredRunning ? 'yes' : 'no') },
      { key: 'runtime', label: t('runtime'), children: t(current.restartRequired ? 'restartRequired' : 'loaded') },
    ]} />
    <ParameterSection title="execution" values={parameters?.execution} labels={{
      pollIntervalMs: 'pollIntervalMs',
      operationTimeoutMs: 'operationTimeoutMs',
      leaseTtlMs: 'leaseTtlMs',
      leverage: 'savedLeverage',
    }} />
    {makerEditable && <MakerParametersForm key={`${current.revision}:${current.controlVersion}`} current={current} saving={saving} onSubmit={(values) => void submit(values)} />}
    {parameters?.marketMaker && !makerEditable && <ParameterSection title="market_maker" values={parameters.marketMaker} labels={{
      depth: 'depth',
      quantityFraction: 'makerQuantityFraction',
      replacementFraction: 'replacementFraction',
      bridgeSlots: 'bridgeSlots',
    }} />}
    {parameters?.grid && <ParameterSection title="grid" values={parameters.grid} labels={{
      lowerPrice: 'lowerPrice',
      upperPrice: 'upperPrice',
      gridCount: 'gridCount',
      totalBudget: 'totalBudget',
      perOrderNotional: 'perOrderNotional',
      inventoryLimit: 'inventoryLimit',
      maxMarketAgeMs: 'maxMarketAgeMs',
    }} />}
    {parameters?.longGrid && <ParameterSection title="grid" values={parameters.longGrid} labels={{
      spacingFraction: 'spacingFraction',
      stopLossFraction: 'stopLossFraction',
      orderNotional: 'orderNotional',
      maximumPositionNotional: 'maximumPositionNotional',
      openOnStart: 'openOnStart',
      haltAfterStopLoss: 'haltAfterStopLoss',
    }} />}
    {parameters?.washTrade && <ParameterSection title="wash_trade" values={parameters.washTrade} labels={{
      developmentOnly: 'developmentOnly',
      mode: 'mode',
      runId: 'runId',
      intervalMs: 'intervalMs',
      maximumEvents: 'maximumEvents',
      quantity: 'quantity',
      maximumNotional: 'washMaximumNotional',
      quantityFraction: 'quantityFraction',
    }} />}
  </Drawer>;
}
