import * as React from 'react';
import { FlexItem, Skeleton, Menu, MenuContent, MenuList, MenuItem } from '@patternfly/react-core';
import { gql, useMutation, useQuery } from 'urql';
import { useState } from 'react';
import { Layout } from '@app/Unconfigured/Layout';

const nodesQuery = gql`
  {
    availableNodes {
      nodes
    }
  }
`;

const selectNodeMutation = gql`
  mutation SelectNodeMutation($node: String!) {
    selectNode(node: $node) {
      mutationId
    }
  }
`;

const MultiNode: React.FunctionComponent = () => {
  const [result] = useQuery({ query: nodesQuery });
  const [, executeMutation] = useMutation(selectNodeMutation);
  const [activeItem, setActiveItem] = useState('');
  const onClick = (itemID: string) => {
    setActiveItem(itemID);
    void executeMutation({ node: itemID }).then(() => {
      window.location.reload();
    });
  };
  if (result.fetching && result.data === undefined)
    return (
      <React.Fragment>
        <br />
        <Skeleton />
        <br />
        <Skeleton />
        <br />
        <Skeleton />
      </React.Fragment>
    );
  if (result.error)
    return (
      <React.Fragment>
        <p>{JSON.stringify(result.error)}</p>
      </React.Fragment>
    );
  if (result.data === undefined)
    return (
      <React.Fragment>
        <br />
        <Skeleton />
        <br />
        <Skeleton />
        <br />
        <Skeleton />
      </React.Fragment>
    );
  return (
    <Layout title={'Multiple Nodes Found'}>
      <FlexItem style={{ ['paddingTop' as string]: '1rem' }}>
        <p>Please select the node you would like to connect to:</p>
        <FlexItem style={{ ['paddingTop' as string]: '2rem', ['paddingBottom' as string]: '2rem' }}>
          <Menu activeItemId={activeItem}>
            <MenuContent>
              <MenuList>
                {result.data['availableNodes']['nodes'].map((node) => (
                  <MenuItem
                    key={node}
                    itemID={node}
                    onClick={() => {
                      onClick(node);
                    }}
                  >
                    {node}
                  </MenuItem>
                ))}
              </MenuList>
            </MenuContent>
          </Menu>
        </FlexItem>
      </FlexItem>
    </Layout>
  );
};

export { MultiNode };
